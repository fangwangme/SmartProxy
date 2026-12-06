package app

import (
	"context"
	"fmt"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/fetcher"
)

func (m *App) runFetch(ctx context.Context, job *fetchJob) {
	started := time.Now()
	m.jobsMu.Lock()
	url := job.URL
	interval := job.Interval
	defaultProtocol := job.DefaultProtocol
	m.jobsMu.Unlock()
	m.logger.Info("fetching proxy source", "source", job.Name)

	body, err := m.currentFetcher().Fetch(ctx, url)
	if err != nil {
		if ctx.Err() != nil {
			// A reload replaced this job or shutdown cancelled it. That is not
			// evidence about the source, so do not advance its failure count
			// or backoff.
			m.logger.Info("fetch cancelled", "source", job.Name)
			return
		}
		m.fetchFailed(ctx, job, err)
		return
	}
	proxies, rejected := fetcher.ParseLines(string(body), defaultProtocol)
	if rejected > 0 {
		m.logger.Warn("fetcher discarded malformed proxy lines",
			"source", job.Name, "rejected", rejected, "accepted", len(proxies))
	}
	committed := 0
	if len(proxies) > 0 {
		insertCtx, cancel := context.WithTimeout(ctx, m.Config().Database.QueryTimeout)
		err = m.db.InsertProxies(insertCtx, proxies)
		cancel()
		if err != nil {
			m.logger.Error("fetched proxies were not inserted", "source", job.Name, "count", len(proxies), "error", err)
		} else {
			committed = len(proxies)
		}
	}

	m.jobsMu.Lock()
	job.failureCount = 0
	job.nextRun = time.Now().Add(interval)
	task := job.task
	m.jobsMu.Unlock()
	if task == nil || m.scheduler.Current(task) {
		// Clear unconditionally: if a previous success could not reach the
		// database, the stale row must not delay the first fetch after a
		// restart. A replaced task must not clear its replacement's backoff.
		clearCtx, cancel := context.WithTimeout(ctx, m.Config().Database.QueryTimeout)
		if err := m.db.ClearSourceBackoff(clearCtx, job.Name); err != nil {
			m.logger.Warn("could not clear proxy-source backoff state", "source", job.Name, "error", err)
		}
		cancel()
	}

	if committed > 0 {
		// "Serves from the first fetch onward" is the fetch that commits, not
		// the validation cycle that may follow minutes later.
		if err := m.publishReserve(ctx); err != nil {
			m.logger.Warn("reserve publish after fetch failed", "source", job.Name, "error", err)
		}
	}
	m.logger.Info("fetch finished",
		"source", job.Name, "parsed", len(proxies), "rejected", rejected,
		"committed", committed, "duration_s", time.Since(started).Seconds())

	if snapshot := m.store.Snapshot(); snapshot != nil && len(snapshot.Active) == 0 {
		m.scheduler.Launch(validationTask)
	}
}

func (m *App) fetchFailed(ctx context.Context, job *fetchJob, fetchErr error) {
	cfg := m.Config()
	transient := fetcher.IsTransient(fetchErr)
	m.jobsMu.Lock()
	task := job.task
	m.jobsMu.Unlock()
	if task != nil && !m.scheduler.Current(task) {
		m.logger.Info("ignoring failure from a replaced fetch job", "source", job.Name)
		return
	}
	m.jobsMu.Lock()
	job.failureCount++
	failures := job.failureCount
	backoff := fetcher.Backoff(fetcherConfig(cfg.Fetcher), failures, transient)
	nextAttempt := time.Now().Add(backoff)
	job.nextRun = nextAttempt
	m.jobsMu.Unlock()

	class := "persistent"
	if transient {
		class = "transient"
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), cfg.Database.QueryTimeout)
	if err := m.db.UpsertSourceBackoff(persistCtx, job.Name, failures, nextAttempt, class); err != nil {
		m.logger.Warn("could not persist proxy-source backoff state", "source", job.Name, "error", err)
	}
	cancel()
	m.scheduler.SetNextTask(task, nextAttempt)
	m.logger.Warn("proxy source fetch failed; backing off",
		"source", job.Name, "failures", failures, "transient", transient,
		"backoff_s", backoff.Seconds(), "error", fetchErr)
}

func (m *App) syncFromDB(ctx context.Context) error {
	active, err := m.db.GetActiveProxies(ctx)
	if err != nil {
		return fmt.Errorf("active proxy query: %w", err)
	}
	reserve := m.composeReserve(ctx, active)
	snapshot := m.store.ApplySync(active, reserve, nowSeconds())
	m.logPools("source synced", snapshot)
	return nil
}

func (m *App) publishReserve(ctx context.Context) error {
	active := map[string]struct{}{}
	if snapshot := m.store.Snapshot(); snapshot != nil {
		for proxy := range snapshot.Active {
			active[proxy] = struct{}{}
		}
	}
	reserve := m.composeReserve(ctx, active)
	snapshot := m.store.PublishReserve(reserve, nowSeconds())
	m.logPools("candidate pool rebuilt", snapshot)
	return nil
}

func socksPolicy(cfg *config.Config) (allowAny, denyAny bool) {
	shape := domainShape(cfg)
	for _, source := range cfg.Sources.Predefined {
		if shape.AllowsSocks(source) {
			allowAny = true
		} else {
			denyAny = true
		}
	}
	return allowAny, denyAny
}

func mergeUniqueReserve(pages ...[]string) []string {
	seen := make(map[string]struct{})
	var merged []string
	for _, page := range pages {
		for _, proxy := range page {
			if _, ok := seen[proxy]; ok {
				continue
			}
			seen[proxy] = struct{}{}
			merged = append(merged, proxy)
		}
	}
	return merged
}

// reservePage returns the reserve page a source set can use. When every source
// allows socks it is the global page; when none does it is the non-SOCKS page;
// a mixed set gets both, deduplicated.
func (m *App) reservePage(ctx context.Context, cfg *config.Config) ([]string, error) {
	largest := largestPoolSize(cfg)
	allowAny, denyAny := socksPolicy(cfg)
	if !denyAny {
		return m.db.GetReserveProxies(ctx, largest)
	}
	nonSocks, err := m.db.GetReserveProxiesExcludingSocks(ctx, largest)
	if err != nil {
		return nil, err
	}
	if !allowAny {
		return nonSocks, nil
	}
	page, err := m.db.GetReserveProxies(ctx, largest)
	if err != nil {
		return nil, err
	}
	return mergeUniqueReserve(page, nonSocks), nil
}

func (m *App) composeReserve(ctx context.Context, active map[string]struct{}) []string {
	page, err := m.reservePage(ctx, m.Config())
	if err != nil {
		m.logger.Warn("reserve proxy query failed; keeping the previous reserve", "error", err)
		if snapshot := m.store.Snapshot(); snapshot != nil {
			return append([]string(nil), snapshot.Reserve...)
		}
		return nil
	}
	covered := make(map[string]struct{}, len(active)+len(page))
	for proxy := range active {
		covered[proxy] = struct{}{}
	}
	for _, proxy := range page {
		covered[proxy] = struct{}{}
	}
	wanted := m.store.BestRecordsOutside(covered)
	if len(wanted) == 0 {
		return page
	}
	existing, err := m.db.GetExistingProxies(ctx, wanted)
	if err != nil {
		m.logger.Warn("retained proxy lookup failed; keeping the previous reserve", "error", err)
		if snapshot := m.store.Snapshot(); snapshot != nil {
			return append([]string(nil), snapshot.Reserve...)
		}
		return page
	}
	reserve := append([]string(nil), page...)
	for _, proxy := range wanted {
		if _, ok := existing[proxy]; ok {
			reserve = append(reserve, proxy)
		}
	}
	return reserve
}

func nowSeconds() float64 {
	return float64(time.Now().UnixNano()) / float64(time.Second)
}
