package app

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/fangwangme/SmartProxy/internal/api"
	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

// Settings builds the access-control view the HTTP layer consumes. The
// configuration is immutable after publication, so the slices are shared;
// callers must not mutate them.
func (a *App) Settings() api.Settings {
	if settings := a.settings.Load(); settings != nil {
		return *settings
	}
	return settingsFromConfig(a.Config())
}

func (a *App) refreshSettings(cfg *config.Config) {
	settings := settingsFromConfig(cfg)
	a.settings.Store(&settings)
}

func settingsFromConfig(cfg *config.Config) api.Settings {
	return api.Settings{
		Sources:              cfg.Sources.Predefined,
		CORSAllowedOrigins:   cfg.Server.CORSAllowedOrigins,
		AllowedIPs:           cfg.Server.AllowedIPs,
		TrustProxyHeaders:    cfg.Server.TrustProxyHeaders,
		TrustedProxyIPs:      cfg.Server.TrustedProxyIPs,
		MaxFeedbackLatencyMS: cfg.SourcePool.MaxFeedbackLatencyMS,
	}
}

// DailyStats returns one source's totals over [start, end).
func (a *App) DailyStats(ctx context.Context, source string, start, end time.Time) (int64, int64, bool, error) {
	return a.db.GetDailyStats(ctx, source, start, end)
}

// TimeseriesStats returns per-minute rows for one source over [start, end).
func (a *App) TimeseriesStats(ctx context.Context, source string, start, end time.Time) ([]domain.MinuteStat, error) {
	return a.db.GetTimeseriesStats(ctx, source, start, end)
}

// OverviewStats returns every source's minute rows over [start, end).
func (a *App) OverviewStats(ctx context.Context, start, end time.Time) ([]domain.MinuteStat, error) {
	return a.db.GetOverviewStats(ctx, start, end)
}

// CheckDatabase opens the configured database and verifies that the service
// schema is present. It is used by the doctor command.
func CheckDatabase(ctx context.Context, cfg config.DatabaseConfig, logger *slog.Logger) error {
	db, err := storage.Open(ctx, storageOptions(cfg), logger)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Ping(ctx); err != nil {
		return err
	}
	schema, err := db.CheckSchema(ctx)
	if err != nil {
		return err
	}
	if !schema {
		return errors.New("database schema is missing; run config/database_setup.sql")
	}
	return nil
}
