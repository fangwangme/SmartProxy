package app

import (
	"context"
	"fmt"
	"time"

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
	m.jobsMu.Unlock()
	// Clear unconditionally: if a previous success could not reach the
	// database, the stale row must not delay the first fetch after a restart.
	clearCtx, cancel := context.WithTimeout(ctx, m.Config().Database.QueryTimeout)
	if err := m.db.ClearSourceBackoff(clearCtx, job.Name); err != nil {
		m.logger.Warn("could not clear proxy-source backoff state", "source", job.Name, "error", err)
	}
	cancel()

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
	m.scheduler.SetNext(fetchTaskName(job.Name), nextAttempt)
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

func (m *App) composeReserve(ctx context.Context, active map[string]struct{}) []string {
	page, err := m.db.GetReserveProxies(ctx, m.largestPoolSize())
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
