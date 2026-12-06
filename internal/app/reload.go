package app

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/fetcher"
	"github.com/fangwangme/SmartProxy/internal/scheduler"
)

var restartRequired = []string{
	"[database] connection pool",
	"[server] port / connection_limit",
	"[source_pool] proxy_inflight_timeout_seconds",
	"[backup] stats_restore_max_age_hours",
	"[logging] log_dir / log_file_base_name / log_retention_days",
}

// Reload re-reads the config, validates it, queries the database and then
// publishes configuration, sources, reserve and pools in one swap.
func (m *App) Reload(ctx context.Context) (map[string]any, error) {
	// Two HTTP reloads must not interleave their config, store and scheduler
	// swaps. Status and backup gates are per-operation; reload needs one too.
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	started := time.Now()
	old := m.Config()
	next, err := config.Load(m.configPath, m.root)
	if err != nil {
		return nil, err
	}
	if err := next.CheckProductionTarget(); err != nil {
		return nil, err
	}
	if m.restoreMode == "no-restore" {
		next.Backup.Path = config.NoRestorePath(next.Backup.Path)
	}
	// Restart-only settings keep the running values.
	next.Server.Port = old.Server.Port
	next.Server.ConnectionLimit = old.Server.ConnectionLimit
	next.SourcePool.ProxyInflightTimeout = old.SourcePool.ProxyInflightTimeout
	next.Logging = old.Logging
	next.Database.Host = old.Database.Host
	next.Database.Port = old.Database.Port
	next.Database.DBName = old.Database.DBName
	next.Database.User = old.Database.User
	next.Database.Password = old.Database.Password
	next.Database.MinConnections = old.Database.MinConnections
	next.Database.MaxConnections = old.Database.MaxConnections

	backoff, err := m.db.GetSourceBackoffStates(ctx)
	if err != nil {
		m.logger.Warn("reload could not read source backoff state", "error", err)
		backoff = nil
	}
	now := time.Now()
	m.jobsMu.Lock()
	oldJobs := make(map[string]*fetchJob, len(m.jobs))
	for name, job := range m.jobs {
		oldJobs[name] = job
	}
	m.jobsMu.Unlock()

	newJobs := make(map[string]*fetchJob, len(next.Jobs))
	addedJobs := make([]string, 0, len(next.Jobs))
	removedJobs := make([]string, 0, len(oldJobs))
	for _, definition := range next.Jobs {
		job := &fetchJob{
			Name:            definition.Name,
			URL:             definition.URL,
			DefaultProtocol: definition.DefaultProtocol,
			Interval:        definition.Interval,
			nextRun:         now,
		}
		if previous, ok := oldJobs[definition.Name]; ok && jobIdentityMatches(previous, job) {
			// Keep the object the running task already updates, so the map and
			// the closure never diverge on failure count or schedule.
			newJobs[definition.Name] = previous
			continue
		}
		addedJobs = append(addedJobs, definition.Name)
		if state, ok := backoff[definition.Name]; ok {
			job.failureCount = state.FailureCount
			if state.NextAttemptAt.After(now) {
				job.nextRun = state.NextAttemptAt
			}
		}
		newJobs[definition.Name] = job
	}
	for name := range oldJobs {
		if _, ok := newJobs[name]; !ok {
			removedJobs = append(removedJobs, name)
		}
	}
	sort.Strings(addedJobs)
	sort.Strings(removedJobs)

	oldSources := map[string]struct{}{}
	for _, source := range old.Sources.Predefined {
		oldSources[source] = struct{}{}
	}
	newSources := map[string]struct{}{}
	addedSources := make([]string, 0, len(next.Sources.Predefined))
	removedSources := make([]string, 0, len(old.Sources.Predefined))
	for _, source := range next.Sources.Predefined {
		newSources[source] = struct{}{}
		if _, ok := oldSources[source]; !ok {
			addedSources = append(addedSources, source)
		}
	}
	for source := range oldSources {
		if _, ok := newSources[source]; !ok {
			removedSources = append(removedSources, source)
		}
	}
	sort.Strings(addedSources)
	sort.Strings(removedSources)

	// Compute the reserve page and retained records before publishing.
	active := map[string]struct{}{}
	if snapshot := m.store.Snapshot(); snapshot != nil {
		for proxy := range snapshot.Active {
			active[proxy] = struct{}{}
		}
	}
	largest := next.SourcePool.CandidatePoolSize
	for _, override := range next.SourcePool.Overrides {
		if override.CandidatePoolSize != nil && *override.CandidatePoolSize > largest {
			largest = *override.CandidatePoolSize
		}
	}
	page, err := m.db.GetReserveProxies(ctx, largest)
	if err != nil {
		return nil, fmt.Errorf("reload reserve query: %w", err)
	}
	covered := make(map[string]struct{}, len(active)+len(page))
	for proxy := range active {
		covered[proxy] = struct{}{}
	}
	for _, proxy := range page {
		covered[proxy] = struct{}{}
	}
	// Parameters must be in place before deriving the retained records: pool
	// widths are part of the new configuration. This is a memory-only copy.
	params := storeParams(next)
	wanted := m.store.BestRecordsOutsideWith(params, covered)
	reserve := append([]string(nil), page...)
	if len(wanted) > 0 {
		existing, err := m.db.GetExistingProxies(ctx, wanted)
		if err != nil {
			return nil, fmt.Errorf("reload retained proxy lookup: %w", err)
		}
		for _, proxy := range wanted {
			if _, ok := existing[proxy]; ok {
				reserve = append(reserve, proxy)
			}
		}
	}

	// One swap.
	snapshot := m.store.ApplyReload(params, reserve, nowSeconds())
	m.cfgMu.Lock()
	m.cfg = next
	m.cfgMu.Unlock()
	m.refreshSettings(next)
	m.setFetcher(fetcher.New(fetcherConfig(next.Fetcher)))
	m.db.SetWritePolicy(next.Database.WriteMaxRetries, next.Database.WriteRetryBase, next.Database.QueryTimeout)

	m.jobsMu.Lock()
	m.jobs = newJobs
	oldTasks := m.jobTasks
	m.jobTasks = make(map[string]*scheduler.Task, len(newJobs))
	m.jobsMu.Unlock()
	for name := range oldJobs {
		if _, removed := newJobs[name]; !removed {
			m.scheduler.Remove(fetchTaskName(name))
			continue
		}
		if !jobIdentityMatches(oldJobs[name], newJobs[name]) {
			m.scheduler.Remove(fetchTaskName(name))
		}
	}
	for name, job := range newJobs {
		if task, ok := oldTasks[name]; ok && jobIdentityMatches(oldJobs[name], job) {
			m.jobsMu.Lock()
			job.task = task
			m.jobTasks[name] = task
			m.jobsMu.Unlock()
			continue
		}
		jobs := job
		task := m.scheduler.Add(fetchTaskName(name), jobs.Interval, jobs.nextRun, func(ctx context.Context) {
			m.runFetch(ctx, jobs)
		})
		m.jobsMu.Lock()
		jobs.task = task
		m.jobTasks[name] = task
		m.jobsMu.Unlock()
	}
	m.retunePeriodicTasks(next)
	m.refreshDashboardSources(ctx)

	for _, warning := range next.Warnings {
		m.logger.Warn(warning)
	}
	m.logDrift(next.CheckDrift(config.ExamplePath(m.root)))
	m.logPools("candidate pool rebuilt", snapshot)
	m.logger.Info("configuration reloaded",
		"added_jobs", addedJobs, "removed_jobs", removedJobs,
		"added_sources", addedSources, "removed_sources", removedSources,
		"duration_s", time.Since(started).Seconds())

	return map[string]any{
		"added_fetcher_jobs":         addedJobs,
		"removed_fetcher_jobs":       removedJobs,
		"added_predefined_sources":   addedSources,
		"removed_predefined_sources": removedSources,
		"restart_required_for":       restartRequired,
		"source_pool_overrides":      overrideSummary(next),
	}, nil
}

func (m *App) retunePeriodicTasks(cfg *config.Config) {
	m.scheduler.SetInterval(validationTask, cfg.Scheduler.ValidationInterval)
	m.scheduler.SetInterval(flushTask, cfg.Scheduler.StatsFlushInterval)
	m.scheduler.SetInterval(sourceRefreshTask, cfg.Scheduler.SourceRefresh)
	m.scheduler.SetInterval(poolRefreshTask, cfg.SourcePool.PoolRefresh)
	if cfg.Backup.Enabled {
		if m.scheduler.Has(backupTask) {
			m.scheduler.SetInterval(backupTask, cfg.Backup.Interval)
		} else {
			m.scheduler.Add(backupTask, cfg.Backup.Interval, time.Now().Add(cfg.Backup.Interval), m.runBackup)
		}
	} else {
		m.scheduler.Remove(backupTask)
	}
}

func overrideSummary(cfg *config.Config) map[string]map[string]any {
	result := make(map[string]map[string]any, len(cfg.SourcePool.Overrides))
	for source, override := range cfg.SourcePool.Overrides {
		values := map[string]any{}
		if override.CandidatePoolSize != nil {
			values["candidate_pool_size"] = *override.CandidatePoolSize
		}
		if override.ExplorationSlots != nil {
			values["exploration_slots"] = *override.ExplorationSlots
		}
		if override.SoftmaxTemperature != nil {
			values["softmax_temperature"] = *override.SoftmaxTemperature
		}
		if override.SupportsSocks != nil {
			values["supports_socks"] = *override.SupportsSocks
		}
		result[source] = values
	}
	return result
}
