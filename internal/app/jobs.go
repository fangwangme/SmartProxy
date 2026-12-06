package app

import (
	"context"
	"sort"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/scheduler"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

type fetchJob struct {
	Name            string
	URL             string
	DefaultProtocol string
	Interval        time.Duration

	failureCount int
	nextRun      time.Time
	task         *scheduler.Task
}

const (
	validationTask    = "validation"
	flushTask         = "feedback_flush"
	backupTask        = "backup"
	sourceRefreshTask = "source_refresh"
	poolRefreshTask   = "pool_refresh"
	proxyCleanupTask  = "proxy_cleanup"
)

func fetchTaskName(name string) string { return "fetch:" + name }

func (m *App) loadJobs(cfg *config.Config) {
	var backoff map[string]storage.BackoffState
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	states, err := m.db.GetSourceBackoffStates(ctx)
	cancel()
	if err != nil {
		m.logger.Warn("could not restore proxy-source backoff state", "error", err)
	} else {
		backoff = states
	}
	now := time.Now()
	jobs := make(map[string]*fetchJob, len(cfg.Jobs))
	for _, definition := range cfg.Jobs {
		job := &fetchJob{
			Name:            definition.Name,
			URL:             definition.URL,
			DefaultProtocol: definition.DefaultProtocol,
			Interval:        definition.Interval,
			nextRun:         now,
		}
		if state, ok := backoff[definition.Name]; ok {
			job.failureCount = state.FailureCount
			if state.NextAttemptAt.After(now) {
				job.nextRun = state.NextAttemptAt
			}
		}
		jobs[definition.Name] = job
	}
	m.jobsMu.Lock()
	m.jobs = jobs
	m.jobsMu.Unlock()
	m.logger.Info("loaded proxy source fetcher jobs", "count", len(jobs))
}

func (m *App) wireScheduler(start time.Time) {
	cfg := m.Config()
	// v3.3.8 ran validation and the feedback flush on its first scheduler
	// iteration. Doing the same here publishes a fresh validation result and
	// flush timestamp immediately after a restart, so /ready does not stay
	// 503 for a whole interval; restore, sync and the source refresh have
	// already completed before this point.
	m.scheduler.Add(validationTask, cfg.Scheduler.ValidationInterval, start, m.runValidation)
	m.scheduler.Add(flushTask, cfg.Scheduler.StatsFlushInterval, start, m.runFlush)
	m.scheduler.Add(sourceRefreshTask, cfg.Scheduler.SourceRefresh, start.Add(cfg.Scheduler.SourceRefresh), m.runSourceRefresh)
	m.scheduler.Add(poolRefreshTask, cfg.SourcePool.PoolRefresh, start.Add(cfg.SourcePool.PoolRefresh), m.runPoolRefresh)
	m.scheduler.Add(proxyCleanupTask, 24*time.Hour, start, m.runProxyCleanup)
	if cfg.Backup.Enabled {
		m.scheduler.Add(backupTask, cfg.Backup.Interval, start.Add(cfg.Backup.Interval), m.runBackup)
	}
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	m.jobTasks = make(map[string]*scheduler.Task, len(m.jobs))
	for name, job := range m.jobs {
		jobs := job
		task := m.scheduler.Add(fetchTaskName(name), jobs.Interval, jobs.nextRun, func(ctx context.Context) {
			m.runFetch(ctx, jobs)
		})
		jobs.task = task
		m.jobTasks[name] = task
	}
}

func (m *App) runFlush(ctx context.Context) {
	m.Flush(ctx, false)
}

func (m *App) runPoolRefresh(ctx context.Context) {
	started := time.Now()
	m.store.RefreshPools(float64(time.Now().UnixNano()) / float64(time.Second))
	m.setPlanRefreshDuration(time.Since(started).Seconds())
}

const proxyRetention = 30 * 24 * time.Hour

func (m *App) runProxyCleanup(ctx context.Context) {
	cfg := m.Config()
	queryCtx, cancel := context.WithTimeout(ctx, cfg.Database.QueryTimeout)
	removed, err := m.db.DeleteInactiveProxies(queryCtx, time.Now().Add(-proxyRetention))
	cancel()
	if err != nil {
		m.logger.Warn("inactive proxy cleanup failed", "error", err)
		return
	}
	if removed == 0 {
		return
	}
	m.logger.Info("inactive proxies removed", "rows", removed, "retention_days", 30)
	if err := m.syncFromDB(ctx); err != nil {
		m.logger.Warn("proxy sync after cleanup failed", "error", err)
	}
}

func (m *App) runSourceRefresh(ctx context.Context) {
	m.refreshDashboardSources(ctx)
}

func (m *App) runBackup(ctx context.Context) {
	if m.shuttingDown.Load() {
		return
	}
	backupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.Backup(backupCtx)
}

func (m *App) refreshDashboardSources(ctx context.Context) {
	names, err := m.db.GetDistinctSources(ctx)
	if err != nil {
		m.logger.Warn("dashboard source refresh failed; keeping the previous cache", "error", err)
		return
	}
	m.jobsMu.Lock()
	fetcherNames := make(map[string]struct{}, len(m.jobs))
	for name := range m.jobs {
		fetcherNames[name] = struct{}{}
	}
	m.jobsMu.Unlock()
	seen := map[string]struct{}{}
	var sources []string
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, isFetcher := fetcherNames[name]; isFetcher {
			continue
		}
		if len(name) >= len("proxy_source_") && name[:len("proxy_source_")] == "proxy_source_" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		sources = append(sources, name)
	}
	sort.Strings(sources)
	m.dashboardMu.Lock()
	m.dashboardSources = sources
	m.dashboardMu.Unlock()
	m.logger.Info("dashboard sources refreshed", "count", len(sources))
}

func (m *App) largestPoolSize() int {
	cfg := m.Config()
	largest := cfg.SourcePool.CandidatePoolSize
	for _, override := range cfg.SourcePool.Overrides {
		if override.CandidatePoolSize != nil && *override.CandidatePoolSize > largest {
			largest = *override.CandidatePoolSize
		}
	}
	return largest
}

func jobIdentityMatches(left, right *fetchJob) bool {
	return left.URL == right.URL && left.Interval == right.Interval && left.DefaultProtocol == right.DefaultProtocol
}

// PendingJobs reports scheduler single-flight state for metrics.
func (m *App) PendingJobs() map[string]bool {
	return m.scheduler.Pending()
}
