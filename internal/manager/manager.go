// Package manager owns the service lifecycle: startup, scheduling, reload,
// validation, fetching, backup and shutdown.
package manager

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/fetcher"
	"github.com/fangwangme/SmartProxy/internal/persistence"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scheduler"
	"github.com/fangwangme/SmartProxy/internal/scoring"
	"github.com/fangwangme/SmartProxy/internal/state"
	"github.com/fangwangme/SmartProxy/internal/storage"
	"github.com/fangwangme/SmartProxy/internal/version"
)

// Manager is one running service.
type Manager struct {
	root        string
	configPath  string
	restoreMode string
	logger      *slog.Logger

	cfgMu sync.RWMutex
	cfg   *config.Config

	store     *state.Store
	db        *storage.DB
	fetcher   *fetcher.Fetcher
	scheduler *scheduler.Scheduler

	jobsMu   sync.Mutex
	jobs     map[string]*fetchJob
	jobTasks map[string]*scheduler.Task

	dashboardMu       sync.RWMutex
	dashboardSources  []string
	lastSourceRefresh time.Time

	backupGate chan struct{}
	flushGate  chan struct{}

	started      time.Time
	running      atomic.Bool
	shuttingDown atomic.Bool
}

// New loads the config, opens the database and builds the in-memory store.
func New(ctx context.Context, root, configPath, restoreMode string, logger *slog.Logger) (*Manager, error) {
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
	db, err := storage.Open(ctx, cfg.Database, logger)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	backupPath := cfg.Backup.Path
	if restoreMode == "no-restore" {
		backupPath = config.NoRestorePath(backupPath)
	}
	m := &Manager{
		root:        root,
		configPath:  configPath,
		restoreMode: restoreMode,
		logger:      logger,
		cfg:         cfg,
		db:          db,
		store:       state.New(storeParams(cfg), logger),
		fetcher:     fetcher.New(cfg.Fetcher),
		scheduler:   scheduler.New(logger),
		jobs:        map[string]*fetchJob{},
		jobTasks:    map[string]*scheduler.Task{},
		backupGate:  make(chan struct{}, 1),
		flushGate:   make(chan struct{}, 1),
	}
	m.cfg.Backup.Path = backupPath
	m.loadJobs(cfg)
	for _, warning := range cfg.Warnings {
		logger.Warn(warning)
	}
	drift := cfg.CheckDrift(filepath.Join(root, "config", "config.example.ini"))
	m.logDrift(drift)
	return m, nil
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
		Shape: routing.Shape{
			CandidatePoolSize:     cfg.SourcePool.CandidatePoolSize,
			ExplorationSlots:      cfg.SourcePool.ExplorationSlots,
			SoftmaxTemperature:    cfg.SourcePool.SoftmaxTemperature,
			SelectionStrategy:     cfg.SourcePool.SelectionStrategy,
			SelectionWeightFloor:  cfg.SourcePool.SelectionWeightFloor,
			TopTierLoadPercentage: cfg.SourcePool.TopTierLoadPercentage,
			Overrides:             routingOverrides(cfg),
		},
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

func routingOverrides(cfg *config.Config) map[string]routing.Override {
	overrides := make(map[string]routing.Override, len(cfg.SourcePool.Overrides))
	for source, value := range cfg.SourcePool.Overrides {
		overrides[source] = routing.Override{
			CandidatePoolSize:  value.CandidatePoolSize,
			ExplorationSlots:   value.ExplorationSlots,
			SoftmaxTemperature: value.SoftmaxTemperature,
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
// then starts the scheduler with every periodic job due one interval from now.
func (m *Manager) Start(ctx context.Context) error {
	m.started = time.Now()
	m.restore()
	if err := m.syncFromDB(ctx); err != nil {
		m.logger.Error("initial proxy sync failed", "error", err)
	}
	m.refreshDashboardSources(ctx)
	m.wireScheduler(time.Now())
	m.scheduler.Start(ctx)
	m.running.Store(true)
	m.logger.Info("service started",
		"version", m.Version(), "port", m.Config().Server.Port, "root", m.root,
		"duration_s", time.Since(m.started).Seconds())
	return nil
}

// Config returns the current immutable configuration.
func (m *Manager) Config() *config.Config {
	m.cfgMu.RLock()
	defer m.cfgMu.RUnlock()
	return m.cfg
}

// Store returns the reputation store.
func (m *Manager) Store() *state.Store { return m.store }

// DB returns the database layer.
func (m *Manager) DB() *storage.DB { return m.db }

// Version is the display version, including the worktree marker.
func (m *Manager) Version() string {
	return version.Display(m.Config().TestVersion)
}

// Logger returns the service logger.
func (m *Manager) Logger() *slog.Logger { return m.logger }

// Handout draws one proxy for a source.
func (m *Manager) Handout(source string) *state.Handout {
	return m.store.Handout(source)
}

// PremiumHandout draws one premium proxy.
func (m *Manager) PremiumHandout() *state.Handout {
	return m.store.PremiumHandout()
}

// DashboardSources returns the cached list for /api/sources.
func (m *Manager) DashboardSources() []string {
	m.dashboardMu.RLock()
	defer m.dashboardMu.RUnlock()
	if m.dashboardSources == nil {
		return []string{}
	}
	return append([]string(nil), m.dashboardSources...)
}

// Readiness is the /ready and /health dependency view.
type Readiness struct {
	Ready                   bool            `json:"ready"`
	Status                  string          `json:"status"`
	Dependencies            map[string]bool `json:"dependencies"`
	UsableProxies           int             `json:"usable_proxies"`
	MinimumUsableProxies    int             `json:"minimum_usable_proxies"`
	ActiveProxies           int             `json:"active_proxies"`
	ValidationQuorumHealthy bool            `json:"validation_quorum_healthy"`
}

// Ready evaluates every dependency.
func (m *Manager) Ready(ctx context.Context) Readiness {
	cfg := m.Config()
	now := float64(time.Now().UnixNano()) / float64(time.Second)
	database := m.db.Ping(ctx) == nil
	schedulerReady := m.running.Load() && !m.shuttingDown.Load()
	validation := m.store.ValidationReady(now, cfg.Server.ReadinessValidationMaxAge.Seconds())
	flush := m.store.FlushReady(now, cfg.Server.ReadinessFlushMaxAge.Seconds())
	usable, active := m.store.ReadinessCounts()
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
	return Readiness{
		Ready:                   ready,
		Status:                  status,
		Dependencies:            dependencies,
		UsableProxies:           usable,
		MinimumUsableProxies:    cfg.Server.ReadinessMinUsablePool,
		ActiveProxies:           active,
		ValidationQuorumHealthy: m.store.QuorumHealthy(),
	}
}

// StopScheduler cancels scheduled work and waits for it within the drain
// budget.
func (m *Manager) StopScheduler(ctx context.Context, deadline time.Time) {
	m.shuttingDown.Store(true)
	wait := time.Until(deadline)
	if wait < 0 {
		wait = 0
	}
	m.scheduler.Stop(wait)
}

// ShutdownPersistence writes the final backup and flushes the feedback buffer.
func (m *Manager) ShutdownPersistence(ctx context.Context, deadline time.Time) {
	cfg := m.Config()
	if cfg.Backup.Enabled {
		backupCtx, cancel := context.WithDeadline(ctx, deadline)
		result := m.Backup(backupCtx)
		cancel()
		m.logger.Info("shutdown backup finished", "status", result["status"])
	}
	flushCtx, cancel := context.WithDeadline(ctx, deadline)
	flushed := m.Flush(flushCtx, true)
	cancel()
	m.logger.Info("shutdown flush finished", "complete", flushed)
}

// Close releases the database pool.
func (m *Manager) Close() {
	m.db.Close()
}

func (m *Manager) logDrift(drift config.Drift) {
	if !drift.Checked {
		m.logger.Warn("config drift check skipped: example config not readable")
		return
	}
	if len(drift.Missing) > 0 {
		m.logger.Warn("config drift: keys in config.example.ini are missing and fall back to defaults",
			"count", len(drift.Missing))
		for _, entry := range drift.Missing {
			m.logger.Warn("[config-drift] missing", "entry", entry)
		}
	}
	if len(drift.Unknown) > 0 {
		m.logger.Warn("config drift: keys in the live config are absent from the example",
			"count", len(drift.Unknown))
		for _, entry := range drift.Unknown {
			m.logger.Warn("[config-drift] unknown", "entry", entry)
		}
	}
	if len(drift.Missing) == 0 && len(drift.Unknown) == 0 {
		m.logger.Info("config drift check passed")
	}
}

func (m *Manager) restore() {
	cfg := m.Config()
	if m.restoreMode != "normal" {
		m.logger.Info("restore skipped by mode", "mode", m.restoreMode, "path", cfg.Backup.Path)
		return
	}
	now := float64(time.Now().UnixNano()) / float64(time.Second)
	stats, summary, err := persistence.Restore(cfg.Backup.Path, persistence.RestoreParams{
		Scoring: scoring.Params{
			Prior:       cfg.SourcePool.ReliabilityPrior,
			SlowAlpha:   cfg.SourcePool.ReliabilitySlowAlpha,
			FastAlpha:   cfg.SourcePool.ReliabilityFastAlpha,
			HalfLife:    cfg.SourcePool.ReliabilityDecayHalfLife,
			RecentLimit: cfg.SourcePool.ReliabilityRecentLimit,
		},
		MaxLatencyMS: cfg.SourcePool.MaxFeedbackLatencyMS,
		RecentLimit:  cfg.SourcePool.ReliabilityRecentLimit,
		Predefined:   cfg.Sources.Predefined,
		Now:          now,
		MaxAge:       cfg.Backup.RestoreMaxAge,
	})
	switch {
	case err != nil:
		m.logger.Error("stats restore failed; starting at the prior", "error", err)
	case summary.Status != "success":
		m.logger.Warn("stats restore skipped", "reason", summary.Message, "timestamp", summary.Timestamp)
	default:
		m.store.Restore(stats)
		m.logger.Info("stats restored", "sources", summary.RestoredSources, "proxies", summary.RestoredProxies,
			"skipped_sources", summary.SkippedSources)
	}
}
