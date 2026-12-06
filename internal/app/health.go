package app

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// opsState holds the service's operational health outside the scoring lock.
type opsState struct {
	mu sync.Mutex

	validating             bool
	lastFlushSuccess       *float64
	lastValidationSuccess  *float64
	lastValidationHealthy  bool
	validationTargetFails  map[[2]string]int64
	lastBackupDuration     float64
	lastLockHold           float64
	lastPlanRefreshSeconds float64
}

// SetValidating records whether a validation cycle is running.
func (a *App) SetValidating(value bool) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	a.ops.validating = value
}

// SetValidationResult records that a batch committed and whether its target
// quorum was healthy.
func (a *App) SetValidationResult(now float64, healthy bool) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	a.ops.lastValidationSuccess = &now
	a.ops.lastValidationHealthy = healthy
}

func (a *App) validationReady(now float64, maxAge float64) bool {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	return a.ops.lastValidationSuccess != nil && now-*a.ops.lastValidationSuccess <= maxAge
}

func (a *App) quorumHealthy() bool {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	return a.ops.lastValidationHealthy
}

func (a *App) markFlushSuccess(now float64) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	a.ops.lastFlushSuccess = &now
}

func (a *App) flushReady(now, maxAge float64) bool {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	return a.ops.lastFlushSuccess != nil && now-*a.ops.lastFlushSuccess <= maxAge
}

// RecordValidationFailure counts one target failure by class.
func (a *App) RecordValidationFailure(targetIndex int, kind string) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	if a.ops.validationTargetFails == nil {
		a.ops.validationTargetFails = map[[2]string]int64{}
	}
	a.ops.validationTargetFails[[2]string{strconv.Itoa(targetIndex), kind}]++
}

// ValidationFailureCounts returns the per-target failure counters.
func (a *App) ValidationFailureCounts() map[[2]string]int64 {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	copied := make(map[[2]string]int64, len(a.ops.validationTargetFails))
	for key, value := range a.ops.validationTargetFails {
		copied[key] = value
	}
	return copied
}

// Durations returns the diagnostic durations the metrics endpoint exports.
func (a *App) Durations() (backup, lockHold, planRefresh float64) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	return a.ops.lastBackupDuration, a.ops.lastLockHold, a.ops.lastPlanRefreshSeconds
}

// SetBackupMetrics records the last backup's timing.
func (a *App) SetBackupMetrics(duration, lockHold float64) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	a.ops.lastBackupDuration = duration
	a.ops.lastLockHold = lockHold
}

func (a *App) setPlanRefreshDuration(duration float64) {
	a.ops.mu.Lock()
	defer a.ops.mu.Unlock()
	a.ops.lastPlanRefreshSeconds = duration
}

// Status returns the /api/status view.
func (a *App) Status() domain.StatusView {
	_, active, reserve, premium := a.store.PoolCounts()
	counters := a.store.Counters()
	a.ops.mu.Lock()
	validating := a.ops.validating
	a.ops.mu.Unlock()
	return domain.StatusView{
		ActiveProxies:  active,
		ReserveProxies: reserve,
		PremiumProxies: premium,
		IsValidating:   validating,
		Guards:         a.store.GuardStates(),
		UnmatchedTotal: counters.Unmatched,
	}
}

// Counters returns the public feedback counters.
func (a *App) Counters() domain.FeedbackCounters {
	counters := a.store.Counters()
	return domain.FeedbackCounters{
		AcceptedSuccess:  counters.AcceptedSuccess,
		AcceptedFailure:  counters.AcceptedFailure,
		AcceptedUnscored: counters.AcceptedUnscored,
		Unmatched:        counters.Unmatched,
		Duplicate:        counters.Duplicate,
		Mismatch:         counters.Mismatch,
		DedupEvictions:   counters.DedupEvictions,
	}
}

// BufferStats reports the queued minute aggregates and the oldest one's age.
func (a *App) BufferStats(now float64) (int, float64) {
	return a.store.BufferStats(now)
}

// BufferDropped reports aggregates discarded by the feedback retention bound.
func (a *App) BufferDropped() (int64, int64, int64) {
	return a.store.BufferDropped()
}

// ProcessFeedback scores one report.
func (a *App) ProcessFeedback(source, proxy string, status int, latency *float64, failureKind, handoutID string) domain.FeedbackResult {
	return a.store.ProcessFeedback(source, proxy, status, latency, failureKind, handoutID)
}

const readyPingTTL = 5 * time.Second

// databaseReady caches the readiness ping for a short window. The cache also
// stores a failure, so a probe storm cannot hammer a database that is down.
func (a *App) databaseReady(ctx context.Context) bool {
	a.pingMu.Lock()
	defer a.pingMu.Unlock()
	if !a.pingAt.IsZero() && time.Since(a.pingAt) < readyPingTTL {
		return a.pingOK
	}
	ok := a.db.Ping(ctx) == nil
	if ctx.Err() == nil {
		a.pingAt = time.Now()
		a.pingOK = ok
	}
	return ok
}

// Ready evaluates every dependency.
func (a *App) Ready(ctx context.Context) domain.Readiness {
	cfg := a.Config()
	now := float64(time.Now().UnixNano()) / float64(time.Second)
	database := a.databaseReady(ctx)
	schedulerReady := a.running.Load() && !a.shuttingDown.Load()
	validation := a.validationReady(now, cfg.Server.ReadinessValidationMaxAge.Seconds())
	flush := a.flushReady(now, cfg.Server.ReadinessFlushMaxAge.Seconds())
	usable, active, _, _ := a.store.PoolCounts()
	pool := usable >= cfg.Server.ReadinessMinUsablePool
	dependencies := map[string]bool{
		"database":       database,
		"scheduler":      schedulerReady,
		"validation":     validation,
		"feedback_flush": flush,
		"usable_pool":    pool,
	}
	ready := database && schedulerReady && validation && flush && pool
	status := "not_ready"
	if ready {
		status = "ready"
	}
	return domain.Readiness{
		Ready:                   ready,
		Status:                  status,
		Dependencies:            dependencies,
		UsableProxies:           usable,
		MinimumUsableProxies:    cfg.Server.ReadinessMinUsablePool,
		ActiveProxies:           active,
		ValidationQuorumHealthy: a.quorumHealthy(),
	}
}
