// Package app owns the service lifecycle: startup, scheduling, reload,
// validation, fetching, backup and shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fangwangme/SmartProxy/internal/api"
	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/fetcher"
	"github.com/fangwangme/SmartProxy/internal/persistence"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scheduler"
	"github.com/fangwangme/SmartProxy/internal/scoring"
	"github.com/fangwangme/SmartProxy/internal/state"
	"github.com/fangwangme/SmartProxy/internal/storage"
	"github.com/fangwangme/SmartProxy/internal/version"
)

// App is one running service.
type App struct {
	root        string
	configPath  string
	restoreMode string
	logger      *slog.Logger

	cfgMu    sync.RWMutex
	cfg      *config.Config
	reloadMu sync.Mutex

	store     *state.Store
	db        *storage.DB
	fetcher   *fetcher.Fetcher
	fetcherMu sync.RWMutex
	scheduler *scheduler.Scheduler

	jobsMu   sync.Mutex
	jobs     map[string]*fetchJob
	jobTasks map[string]*scheduler.Task

	settings atomic.Pointer[api.Settings]

	dashboardMu      sync.RWMutex
	dashboardSources []string

	backupGate chan struct{}
	flushGate  chan struct{}

	ops opsState

	pingMu sync.Mutex
	pingAt time.Time
	pingOK bool

	started      time.Time
	running      atomic.Bool
	shuttingDown atomic.Bool
}

// New loads the config, opens the database and builds the in-memory store.
func New(ctx context.Context, root, configPath, restoreMode string, logger *slog.Logger) (*App, error) {
	cfg, err := config.Load(configPath, root)
	if err != nil {
		return nil, err
	}
	if err := cfg.CheckProductionTarget(); err != nil {
		return nil, err
	}
	switch restoreMode {
	case "normal", "no-restore":
	default:
		return nil, fmt.Errorf("unknown restore mode %q", restoreMode)
	}
	db, err := storage.Open(ctx, storageOptions(cfg.Database), logger)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// The queries below assume the v3.4.0 schema. Failing here, with the fix
	// in the message, is better than starting and having every fetch and
	// validation cycle fail against a v3.3.8 table.
	schema, err := db.CheckSchema(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("check database schema: %w", err)
	}
	if !schema {
		db.Close()
		return nil, errors.New("database schema is missing the v3.4.0 tables or columns; run config/database_setup.sql once against this database")
	}
	backupPath := cfg.Backup.Path
	if restoreMode == "no-restore" {
		backupPath = config.NoRestorePath(backupPath)
	}
	app := &App{
		root:        root,
		configPath:  configPath,
		restoreMode: restoreMode,
		logger:      logger,
		cfg:         cfg,
		db:          db,
		store:       state.New(storeParams(cfg), logger, buildSnapshot, routing.Draw),
		fetcher:     fetcher.New(fetcherConfig(cfg.Fetcher)),
		scheduler:   scheduler.New(logger),
		jobs:        map[string]*fetchJob{},
		jobTasks:    map[string]*scheduler.Task{},
		backupGate:  make(chan struct{}, 1),
		flushGate:   make(chan struct{}, 1),
	}
	app.cfg.Backup.Path = backupPath
	app.refreshSettings(cfg)
	app.loadJobs(cfg)
	for _, warning := range cfg.Warnings {
		logger.Warn(warning)
	}
	if cfg.Server.ReadinessValidationMaxAge < time.Duration(cfg.Validator.WindowMinutes)*time.Minute+cfg.Scheduler.ValidationInterval {
		logger.Warn("readiness_validation_max_age_seconds is shorter than one revalidation window plus a validation interval; /ready will report not_ready while a fully validated pool is healthy and idle",
			"readiness_validation_max_age", cfg.Server.ReadinessValidationMaxAge,
			"required", time.Duration(cfg.Validator.WindowMinutes)*time.Minute+cfg.Scheduler.ValidationInterval)
	}
	drift := cfg.CheckDrift(config.ExamplePath(root))
	app.logDrift(drift)
	return app, nil
}

func storageOptions(cfg config.DatabaseConfig) storage.Options {
	return storage.Options{
		Host:            cfg.Host,
		Port:            cfg.Port,
		DBName:          cfg.DBName,
		User:            cfg.User,
		Password:        cfg.Password,
		MinConnections:  cfg.MinConnections,
		MaxConnections:  cfg.MaxConnections,
		WriteMaxRetries: cfg.WriteMaxRetries,
		WriteRetryBase:  cfg.WriteRetryBase,
		QueryTimeout:    cfg.QueryTimeout,
	}
}

func fetcherConfig(cfg config.FetcherConfig) fetcher.Config {
	return fetcher.Config{
		ConnectTimeout:      cfg.ConnectTimeout,
		TotalTimeout:        cfg.TotalTimeout,
		Retries:             cfg.Retries,
		RetryDelay:          cfg.RetryDelay,
		BackoffBase:         cfg.BackoffBase,
		BackoffMax:          cfg.BackoffMax,
		BackoffTransientMax: cfg.BackoffTransientMax,
		MaxResponseBytes:    cfg.MaxResponseBytes,
	}
}

func storeParams(cfg *config.Config) state.Params {
	return state.Params{
		Scoring: scoring.Params{
			Prior:       cfg.SourcePool.ReliabilityPrior,
			SlowAlpha:   cfg.SourcePool.ReliabilitySlowAlpha,
			FastAlpha:   cfg.SourcePool.ReliabilityFastAlpha,
			HalfLife:    cfg.SourcePool.ReliabilityDecayHalfLife,
			RecentLimit: cfg.SourcePool.ReliabilityRecentLimit,
		},
		Shape:             domainShape(cfg),
		Baseline:          100 * cfg.SourcePool.ReliabilityPrior,
		PremiumMinUsage:   int64(cfg.SourcePool.PremiumMinUsageCount),
		PremiumPoolSize:   cfg.SourcePool.PremiumPoolSize,
		TopTierSize:       cfg.SourcePool.TopTierSize,
		MaxPoolSize:       cfg.SourcePool.MaxPoolSize,
		StatsMultiplier:   cfg.SourcePool.StatsPoolMaxMultiplier,
		InflightTimeout:   cfg.SourcePool.ProxyInflightTimeout,
		DedupTTL:          dedupTTL(cfg),
		DedupCap:          100000,
		PredefinedSources: append([]string(nil), cfg.Sources.Predefined...),
		DefaultSource:     cfg.Sources.DefaultSource,
		Outage: state.OutageParams{
			Enabled:       cfg.SourcePool.OutageGuardEnabled,
			WindowSize:    cfg.SourcePool.OutageWindowSize,
			WindowMaxSize: cfg.SourcePool.OutageWindowMaxSize,
			MinDistinct:   cfg.SourcePool.OutageMinDistinctProxies,
			FalsePositive: cfg.SourcePool.OutageFalsePositiveBudget,
			BaselineAlpha: cfg.SourcePool.OutageBaselineAlpha,
			HealthyRatio:  cfg.SourcePool.OutageHealthyRatio,
			FailureRatio:  cfg.SourcePool.OutageFailureRatio,
			RecoveryRatio: cfg.SourcePool.OutageRecoveryRatio,
		},
	}
}

func domainShape(cfg *config.Config) domain.Shape {
	supportsSocks := cfg.SourcePool.SupportsSocks
	return domain.Shape{
		CandidatePoolSize:     cfg.SourcePool.CandidatePoolSize,
		ExplorationSlots:      cfg.SourcePool.ExplorationSlots,
		SoftmaxTemperature:    cfg.SourcePool.SoftmaxTemperature,
		SelectionStrategy:     cfg.SourcePool.SelectionStrategy,
		SelectionWeightFloor:  cfg.SourcePool.SelectionWeightFloor,
		TopTierLoadPercentage: cfg.SourcePool.TopTierLoadPercentage,
		SupportsSocks:         &supportsSocks,
		Overrides:             routingOverrides(cfg),
	}
}

func routingOverrides(cfg *config.Config) map[string]domain.Override {
	overrides := make(map[string]domain.Override, len(cfg.SourcePool.Overrides))
	for source, value := range cfg.SourcePool.Overrides {
		overrides[source] = domain.Override{
			CandidatePoolSize:  value.CandidatePoolSize,
			ExplorationSlots:   value.ExplorationSlots,
			SoftmaxTemperature: value.SoftmaxTemperature,
			SupportsSocks:      value.SupportsSocks,
		}
	}
	return overrides
}

func dedupTTL(cfg *config.Config) time.Duration {
	ttl := cfg.SourcePool.ProxyInflightTimeout
	if ttl < 300*time.Second {
		ttl = 300 * time.Second
	}
	return ttl
}

// Start runs restore, the first sync and the first dashboard source refresh,
// then starts the scheduler. Validation and the feedback flush are due on the
// first tick, matching v3.3.8 and making /ready recover immediately; the other
// periodic jobs keep their interval from now. A fetch job is due now unless the
// database holds a future backoff deadline.
func (a *App) Start(ctx context.Context) error {
	a.started = time.Now()
	a.restore()
	if err := a.syncFromDB(ctx); err != nil {
		a.logger.Error("initial proxy sync failed", "error", err)
	}
	a.refreshDashboardSources(ctx)
	a.wireScheduler(time.Now())
	a.scheduler.Start(ctx)
	a.running.Store(true)
	a.logger.Info("service started",
		"version", a.Version(), "port", a.Config().Server.Port, "root", a.root,
		"duration_s", time.Since(a.started).Seconds())
	return nil
}

func (a *App) currentFetcher() *fetcher.Fetcher {
	a.fetcherMu.RLock()
	defer a.fetcherMu.RUnlock()
	return a.fetcher
}

func (a *App) setFetcher(next *fetcher.Fetcher) {
	a.fetcherMu.Lock()
	defer a.fetcherMu.Unlock()
	a.fetcher = next
}

// Config returns the current immutable configuration.
func (a *App) Config() *config.Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

// Version is the display version, including the worktree marker.
func (a *App) Version() string {
	return version.Display(a.Config().TestVersion)
}

// Handout draws one proxy for a source.
func (a *App) Handout(source string) *domain.Handout {
	return a.store.Handout(source)
}

// PremiumHandout draws one premium proxy.
func (a *App) PremiumHandout() *domain.Handout {
	return a.store.PremiumHandout()
}

// DashboardSources returns the cached list for /api/sources.
func (a *App) DashboardSources() []string {
	a.dashboardMu.RLock()
	defer a.dashboardMu.RUnlock()
	if a.dashboardSources == nil {
		return []string{}
	}
	return append([]string(nil), a.dashboardSources...)
}

// StopScheduler cancels scheduled work and waits for it within the drain
// budget.
func (a *App) StopScheduler(ctx context.Context, deadline time.Time) {
	a.shuttingDown.Store(true)
	wait := time.Until(deadline)
	if wait < 0 {
		wait = 0
	}
	a.scheduler.Stop(wait)
}

// ShutdownPersistence writes the final backup and flushes the feedback buffer.
func (a *App) ShutdownPersistence(ctx context.Context, deadline time.Time) {
	cfg := a.Config()
	if cfg.Backup.Enabled {
		backupCtx, cancel := context.WithDeadline(ctx, deadline)
		result := a.Backup(backupCtx)
		cancel()
		a.logger.Info("shutdown backup finished", "status", result["status"])
	}
	flushCtx, cancel := context.WithDeadline(ctx, deadline)
	flushed := a.Flush(flushCtx, true)
	cancel()
	a.logger.Info("shutdown flush finished", "complete", flushed)
}

// Close releases the database pool.
func (a *App) Close() {
	a.db.Close()
}

// RunOptions are the paths one serve process uses.
type RunOptions struct {
	Root        string
	ConfigPath  string
	RestoreMode string
	// OnReady runs once the HTTP listener is bound. The detached start command
	// uses it to signal the parent that this process owns the port.
	OnReady func()
}

// Run serves until the context is cancelled, then drains HTTP, stops the
// scheduler, writes persistence and closes the database.
func Run(ctx context.Context, opts RunOptions, logger *slog.Logger) error {
	// Scheduled work keeps its own lifetime: a shutdown signal drains HTTP
	// first and stops the scheduler only when the drain deadline arrives.
	serviceCtx, serviceCancel := context.WithCancel(context.Background())
	defer serviceCancel()
	app, err := New(serviceCtx, opts.Root, opts.ConfigPath, opts.RestoreMode, logger)
	if err != nil {
		return err
	}
	if err := app.Start(serviceCtx); err != nil {
		app.Close()
		return err
	}
	cfg := app.Config()
	server := api.New(app, filepath.Join(opts.Root, ".local", "dist"), logger)
	serveErr := make(chan error, 1)
	port, connectionLimit := cfg.Server.Port, cfg.Server.ConnectionLimit
	go func() {
		serveErr <- server.ListenAndServe(port, connectionLimit)
	}()
	// Wait for the listener before touching the signal race below. Shutdown
	// before Serve is safe: the server latches the shutting-down flag and
	// Serve returns without accepting. A failed bind is handled through
	// serveErr instead of blocking on a readiness signal that cannot arrive.
	var serveFailure error
	noteServeError := func(err error) {
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server stopped", "error", err)
			serveFailure = err
		}
	}
	ready := false
	select {
	case <-server.Ready():
		ready = true
		if opts.OnReady != nil {
			opts.OnReady()
		}
	case err := <-serveErr:
		noteServeError(err)
	}
	if ready {
		select {
		case <-ctx.Done():
			logger.Info("shutdown signal received")
		case err := <-serveErr:
			noteServeError(err)
		}
	}

	// The signal context is already cancelled; draining and persistence need
	// their own deadline budget. Re-read the config so a reloaded shutdown
	// deadline is the one the stop command will use.
	cfg = app.Config()
	shutdownCtx := context.Background()
	shutdownStarted := time.Now()
	deadline := shutdownStarted.Add(cfg.Server.ShutdownDeadline)
	reserve := 0.4 * cfg.Server.ShutdownDeadline.Seconds()
	if reserve < 1 {
		reserve = 1
	}
	if reserve > 8 {
		reserve = 8
	}
	drainDeadline := deadline.Add(-time.Duration(reserve * float64(time.Second)))
	drainCtx, drainCancel := context.WithDeadline(shutdownCtx, drainDeadline)
	logger.Info("shutdown: draining http", "deadline_s", cfg.Server.ShutdownDeadline.Seconds())
	if err := server.Shutdown(drainCtx); err != nil {
		logger.Warn("http drain deadline reached; closing remaining connections", "error", err)
		server.Close()
	}
	server.WaitInflight(drainCtx)
	drainCancel()
	app.StopScheduler(shutdownCtx, drainDeadline)
	logger.Info("shutdown: writing persistence")
	app.ShutdownPersistence(shutdownCtx, deadline)
	app.Close()
	logger.Info("shutdown complete", "duration_s", time.Since(shutdownStarted).Seconds())
	return serveFailure
}

func (a *App) logDrift(drift config.Drift) {
	if !drift.Checked {
		a.logger.Warn("config drift check skipped: example config not readable")
		return
	}
	if len(drift.Missing) > 0 {
		a.logger.Warn("config drift: keys in config.example.toml are missing and fall back to defaults",
			"count", len(drift.Missing))
		for _, entry := range drift.Missing {
			a.logger.Warn("[config-drift] missing", "entry", entry)
		}
	}
	if len(drift.Unknown) > 0 {
		a.logger.Warn("config drift: keys in the live config are absent from the example",
			"count", len(drift.Unknown))
		for _, entry := range drift.Unknown {
			a.logger.Warn("[config-drift] unknown", "entry", entry)
		}
	}
	if len(drift.Missing) == 0 && len(drift.Unknown) == 0 {
		a.logger.Info("config drift check passed")
	}
}

func (a *App) restore() {
	cfg := a.Config()
	if a.restoreMode != "normal" {
		a.logger.Info("restore skipped by mode", "mode", a.restoreMode, "path", cfg.Backup.Path)
		return
	}
	now := float64(time.Now().UnixNano()) / float64(time.Second)
	params := scoring.Params{
		Prior:       cfg.SourcePool.ReliabilityPrior,
		SlowAlpha:   cfg.SourcePool.ReliabilitySlowAlpha,
		FastAlpha:   cfg.SourcePool.ReliabilityFastAlpha,
		HalfLife:    cfg.SourcePool.ReliabilityDecayHalfLife,
		RecentLimit: cfg.SourcePool.ReliabilityRecentLimit,
	}
	stats, summary, err := persistence.Restore(cfg.Backup.Path, persistence.RestoreParams{
		Prior: params.Prior,
		AgeTo: func(stat *domain.ProxyStat, at float64) {
			scoring.AgeTo(stat, params, at)
		},
		Replay: func(stat *domain.ProxyStat, results []domain.Result, at float64) {
			scoring.Replay(stat, params, results, at)
		},
		MaxLatencyMS: cfg.SourcePool.MaxFeedbackLatencyMS,
		RecentLimit:  cfg.SourcePool.ReliabilityRecentLimit,
		Predefined:   cfg.Sources.Predefined,
		Now:          now,
		MaxAge:       cfg.Backup.RestoreMaxAge,
	})
	switch {
	case err != nil:
		a.logger.Error("stats restore failed; starting at the prior", "error", err)
	case summary.Status != "success":
		a.logger.Warn("stats restore skipped", "reason", summary.Message, "timestamp", summary.Timestamp)
	default:
		a.store.Restore(stats)
		a.logger.Info("stats restored", "sources", summary.RestoredSources, "proxies", summary.RestoredProxies,
			"skipped_sources", summary.SkippedSources)
	}
}
