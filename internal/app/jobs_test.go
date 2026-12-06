package app

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/scheduler"
)

func TestWireSchedulerRunsValidationAndFlushOnTheFirstTick(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Scheduler.ValidationInterval = 120 * time.Second
	cfg.Scheduler.StatsFlushInterval = 60 * time.Second
	cfg.Scheduler.SourceRefresh = 300 * time.Second
	cfg.SourcePool.PoolRefresh = 45 * time.Second
	cfg.Backup.Enabled = false
	app := &App{
		cfg:       cfg,
		logger:    logger,
		scheduler: scheduler.New(logger),
		jobs:      map[string]*fetchJob{},
	}
	start := time.Now()
	app.wireScheduler(start)

	for name, want := range map[string]time.Time{
		validationTask:    start,
		flushTask:         start,
		sourceRefreshTask: start.Add(cfg.Scheduler.SourceRefresh),
		poolRefreshTask:   start.Add(cfg.SourcePool.PoolRefresh),
	} {
		got, ok := app.scheduler.NextRun(name)
		if !ok || !got.Equal(want) {
			t.Fatalf("%s next run = %v (ok=%v), want %v", name, got, ok, want)
		}
	}
}
