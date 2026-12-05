package app

import (
	"context"
	"time"

	"github.com/fangwangme/SmartProxy/internal/persistence"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

func acquire(gate chan struct{}, ctx context.Context) bool {
	select {
	case gate <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func release(gate chan struct{}) { <-gate }

// Backup writes one point-in-time snapshot. The reputation copy happens under
// the store lock; encoding and fsync happen after it is released.
func (m *App) Backup(ctx context.Context) map[string]any {
	if !acquire(m.backupGate, ctx) {
		return map[string]any{"status": "deferred", "message": "backup deadline exhausted"}
	}
	defer release(m.backupGate)
	started := time.Now()
	stats := m.store.CopyForBackup()
	lockHold := time.Since(started).Seconds()
	cfg := m.Config()
	sources, proxies, err := persistence.Write(ctx, cfg.Backup.Path, stats, time.Now())
	m.SetBackupMetrics(time.Since(started).Seconds(), lockHold)
	if err != nil {
		m.logger.Error("stats backup failed", "error", err, "duration_s", time.Since(started).Seconds())
		return map[string]any{"status": "error", "message": err.Error(), "path": cfg.Backup.Path}
	}
	m.logger.Info("stats backup completed",
		"sources", sources, "proxies", proxies, "path", cfg.Backup.Path,
		"duration_s", time.Since(started).Seconds(), "lock_hold_s", lockHold)
	return map[string]any{
		"status":        "success",
		"path":          cfg.Backup.Path,
		"sources":       sources,
		"total_proxies": proxies,
	}
}

// Flush persists eligible minute aggregates. In shutdown mode it drains the
// buffer repeatedly, so records that arrived while an earlier retry was
// pending are not left behind.
func (m *App) Flush(ctx context.Context, includeCurrent bool) bool {
	if !acquire(m.flushGate, ctx) {
		m.logger.Warn("feedback flush deferred: deadline exhausted")
		return false
	}
	defer release(m.flushGate)
	started := time.Now()
	for {
		now := float64(time.Now().UnixNano()) / float64(time.Second)
		flushID, records := m.store.PrepareFlush(includeCurrent, now)
		if len(records) == 0 {
			m.markFlushSuccess(now)
			return true
		}
		converted := make([]storage.MinuteRecord, len(records))
		for index, record := range records {
			converted[index] = storage.MinuteRecord{
				Minute:  time.Unix(record.Minute*60, 0).UTC(),
				Source:  record.Source,
				Success: record.Success,
				Failure: record.Failure,
			}
		}
		if err := m.db.FlushFeedbackStats(ctx, converted, flushID); err != nil {
			m.logger.Error("feedback aggregate flush failed; snapshot remains queued", "error", err)
			return false
		}
		m.store.CommitFlush(records, float64(time.Now().UnixNano())/float64(time.Second))
		m.markFlushSuccess(float64(time.Now().UnixNano()) / float64(time.Second))
		m.logger.Info("feedback aggregates flushed", "records", len(records), "flush_id", flushID,
			"duration_s", time.Since(started).Seconds())
		if !includeCurrent {
			return true
		}
	}
}
