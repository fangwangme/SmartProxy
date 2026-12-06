package app

import (
	"context"
	"fmt"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/storage"
	"github.com/fangwangme/SmartProxy/internal/validator"
)

type batchCounts struct {
	newProxies   int
	revalidated  int
	supplemented int
}

func (m *App) runValidation(ctx context.Context) {
	cfg := m.Config()
	rows, counts, err := m.collectBatch(ctx, cfg)
	if err != nil {
		m.logger.Error("validation batch collection failed", "error", err)
		return
	}
	if len(rows) == 0 {
		m.logger.Info("no proxies to validate this cycle; refreshing pools")
		if err := m.syncFromDB(ctx); err != nil {
			m.logger.Warn("proxy sync failed", "error", err)
		}
		return
	}
	m.SetValidating(true)
	defer m.SetValidating(false)
	started := time.Now()
	batchStart, err := m.db.Now(ctx)
	if err != nil {
		m.logger.Error("validation batch clock query failed", "error", err)
		return
	}
	m.logger.Info("validation batch starting",
		"proxies", len(rows), "new", counts.newProxies,
		"revalidation", counts.revalidated, "supplemented", counts.supplemented)

	lookup := make(map[int64]string, len(rows))
	for _, row := range rows {
		lookup[row.ID] = row.Proxy.URL()
	}
	v := validator.New(validator.Config{
		Targets:            cfg.Validator.Targets,
		SuccessThreshold:   cfg.Validator.SuccessThreshold,
		TargetMinSamples:   cfg.Validator.TargetMinSamples,
		Timeout:            cfg.Validator.Timeout,
		ConnectTimeout:     cfg.Validator.ConnectTimeout,
		InsecureSkipVerify: cfg.Validator.TLSInsecureSkipVerify,
		Workers:            cfg.Validator.Workers,
	})
	resultsCh := make(chan validator.Result, len(rows))
	committerDone := make(chan struct{})
	commitState := &validationCommitState{recordedFailures: map[int64]struct{}{}}
	go m.commitValidationChunks(resultsCh, committerDone, batchStart, cfg, lookup, commitState)

	results, metadata := v.Validate(ctx, rows, func(targetIndex int, kind string) {
		m.RecordValidationFailure(targetIndex, kind)
	}, func(result validator.Result) {
		resultsCh <- result
	})
	close(resultsCh)
	<-committerDone

	failureIDs := make([]int64, 0, len(results))
	completed := 0
	successes := 0
	failures := 0
	for _, result := range results {
		if result.ID == 0 {
			continue
		}
		completed++
		if result.Success {
			successes++
			continue
		}
		failures++
		if _, recorded := commitState.recordedFailures[result.ID]; recorded {
			failureIDs = append(failureIDs, result.ID)
		}
	}
	if err := commitValidationSchedules(context.Background(), m.db, cfg, batchStart, failureIDs, metadata.QuorumHealthy); err != nil {
		m.logger.Error("validation backoff commit failed", "error", err)
	}
	if !metadata.QuorumHealthy {
		m.logger.Warn("validation target quorum is unhealthy; failure schedules were not advanced",
			"healthy_targets", metadata.HealthyTargets)
	}
	if commitState.committed {
		m.SetValidationResult(nowSeconds(), metadata.QuorumHealthy)
	}

	passRate := 0.0
	if completed > 0 {
		passRate = float64(successes) / float64(completed) * 100
	}
	failureKinds := map[int]map[string]int{}
	for _, result := range results {
		for _, target := range result.TargetResults {
			if !target.Tested || target.Success {
				continue
			}
			if failureKinds[target.Index] == nil {
				failureKinds[target.Index] = map[string]int{}
			}
			failureKinds[target.Index][target.FailureKind]++
		}
	}
	for index, target := range cfg.Validator.Targets {
		successes := 0
		if index < len(metadata.SuccessesByTarget) {
			successes = metadata.SuccessesByTarget[index]
		}
		m.logger.Info("validation target result",
			"target", target, "successes", successes,
			"failure_kinds", failureKinds[index], "healthy", metadata.HealthyTargets[index])
	}
	m.logger.Info("validation batch finished",
		"completed", completed, "planned", len(rows),
		"success", successes, "failure", failures,
		"pass_rate_percent", passRate,
		"quorum_healthy", metadata.QuorumHealthy,
		"duration_s", time.Since(started).Seconds())
	if err := m.syncFromDB(ctx); err != nil {
		m.logger.Warn("proxy sync after validation failed", "error", err)
	}
}

// validationCommitSucceeded reports whether at least one non-empty update
// committed. An empty update returns nil even when its operation was never
// attempted, so the errors alone cannot decide this.
func validationCommitSucceeded(successes, failures int, successErr, failureErr error) bool {
	return (successes > 0 && successErr == nil) || (failures > 0 && failureErr == nil)
}

// commitValidationChunks commits every 250 results or 5 seconds, whichever
// comes first, so routing sees verdicts before the slowest proxy finishes.
type validationCommitState struct {
	committed        bool
	recordedFailures map[int64]struct{}
}

func (m *App) commitValidationChunks(results <-chan validator.Result, done chan<- struct{}, batchStart time.Time, cfg *config.Config, lookup map[int64]string, state *validationCommitState) {
	defer close(done)
	var pending []validator.Result
	var pendingSuccess, pendingFailure []string
	lastApply := time.Time{}
	applyActive := func(force bool) {
		if len(pendingSuccess) == 0 && len(pendingFailure) == 0 {
			return
		}
		if !force && time.Since(lastApply) < time.Second {
			return
		}
		m.store.ApplyActiveDelta(pendingSuccess, pendingFailure, nowSeconds())
		pendingSuccess, pendingFailure = nil, nil
		lastApply = time.Now()
	}
	defer applyActive(true)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	flush := func() {
		if len(pending) == 0 {
			return
		}
		successes := make([]storage.SuccessResult, 0, len(pending))
		failures := make([]int64, 0, len(pending))
		successURLs := make([]string, 0, len(pending))
		failureURLs := make([]string, 0, len(pending))
		for _, result := range pending {
			if result.Success {
				successes = append(successes, storage.SuccessResult{ID: result.ID, Latency: result.LatencyMS})
				successURLs = append(successURLs, lookup[result.ID])
			} else {
				failures = append(failures, result.ID)
				failureURLs = append(failureURLs, lookup[result.ID])
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), cfg.Database.QueryTimeout)
		successErr := m.db.CommitValidationSuccesses(ctx, batchStart, cfg.Validator.WindowMinutes, successes)
		failureErr := m.db.CommitValidationFailures(ctx, batchStart, cfg.Validator.WindowMinutes, failures)
		cancel()
		if successErr != nil {
			m.logger.Error("validation success chunk commit failed", "error", successErr)
			successURLs = nil
		}
		if failureErr != nil {
			m.logger.Error("validation failure chunk commit failed", "error", failureErr)
			failureURLs = nil
		}
		if validationCommitSucceeded(len(successes), len(failures), successErr, failureErr) {
			state.committed = true
		}
		if failureErr == nil {
			for _, id := range failures {
				state.recordedFailures[id] = struct{}{}
			}
		}
		if len(successURLs) > 0 || len(failureURLs) > 0 {
			pendingSuccess = append(pendingSuccess, successURLs...)
			pendingFailure = append(pendingFailure, failureURLs...)
			applyActive(false)
		}
		pending = pending[:0]
	}
	for {
		select {
		case result, ok := <-results:
			if !ok {
				flush()
				return
			}
			if result.ID == 0 {
				continue
			}
			pending = append(pending, result)
			if len(pending) >= 250 {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (m *App) collectBatch(ctx context.Context, cfg *config.Config) ([]domain.ValidationCandidate, batchCounts, error) {
	counts := batchCounts{}
	limit := cfg.Validator.BatchLimit
	newBudget := int(float64(limit) * cfg.Validator.NewProxyRatio)
	revalidateBudget := limit - newBudget

	newProxies, err := m.db.GetNewProxiesToValidate(ctx, newBudget)
	if err != nil {
		return nil, counts, fmt.Errorf("new proxy query: %w", err)
	}
	revalidate, err := m.db.GetActiveProxiesToRevalidate(ctx, cfg.Validator.WindowMinutes, revalidateBudget)
	if err != nil {
		return nil, counts, fmt.Errorf("revalidation proxy query: %w", err)
	}
	if unused := newBudget - len(newProxies); unused > 0 && len(revalidate) == revalidateBudget {
		more, err := m.db.GetActiveProxiesToRevalidate(ctx, cfg.Validator.WindowMinutes, revalidateBudget+unused)
		if err != nil {
			return nil, counts, fmt.Errorf("revalidation donation query: %w", err)
		}
		if len(more) > revalidateBudget {
			revalidate = append(revalidate, more[revalidateBudget:]...)
		}
	}
	if unused := revalidateBudget - len(revalidate); unused > 0 && len(newProxies) == newBudget {
		more, err := m.db.GetNewProxiesToValidate(ctx, newBudget+unused)
		if err != nil {
			return nil, counts, fmt.Errorf("new proxy donation query: %w", err)
		}
		if len(more) > newBudget {
			newProxies = append(newProxies, more[newBudget:]...)
		}
	}
	counts.newProxies = len(newProxies)
	counts.revalidated = len(revalidate)

	batch := make([]domain.ValidationCandidate, 0, len(newProxies)+len(revalidate))
	seen := map[int64]struct{}{}
	for _, row := range append(append([]domain.ValidationCandidate(nil), newProxies...), revalidate...) {
		if _, duplicate := seen[row.ID]; duplicate {
			continue
		}
		seen[row.ID] = struct{}{}
		batch = append(batch, row)
	}
	if len(batch) < cfg.Validator.SupplementThreshold {
		needed := cfg.Validator.SupplementThreshold - len(batch)
		exclude := make([]int64, 0, len(batch))
		for _, row := range batch {
			exclude = append(exclude, row.ID)
		}
		failed, err := m.db.GetEligibleFailedProxies(ctx, cfg.Validator.WindowMinutes,
			cfg.Validator.MaxValidationsPerWindow, needed, exclude)
		if err != nil {
			return nil, counts, fmt.Errorf("failed proxy query: %w", err)
		}
		for _, row := range failed {
			if _, exists := seen[row.ID]; exists {
				continue
			}
			seen[row.ID] = struct{}{}
			batch = append(batch, row)
			counts.supplemented++
		}
	}
	return batch, counts, nil
}

// commitValidationSchedules advances the failure streak only when the batch's
// target quorum was healthy; a target outage is not evidence about a proxy.
func commitValidationSchedules(ctx context.Context, db *storage.DB, cfg *config.Config, batchStart time.Time, failureIDs []int64, quorumHealthy bool) error {
	if !quorumHealthy {
		return nil
	}
	commitCtx, cancel := context.WithTimeout(ctx, cfg.Database.QueryTimeout)
	defer cancel()
	return db.CommitValidationBackoff(commitCtx, batchStart, failureIDs, cfg.Validator.FailedBackoffMax)
}
