//go:build integration

package app

import (
	"context"
	"io"
	"log/slog"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

func testDatabase(t *testing.T) (*storage.DB, *pgxpool.Pool, *config.Config) {
	t.Helper()
	dsn := os.Getenv("SMARTPROXY_TEST_DSN")
	if dsn == "" {
		t.Skip("SMARTPROXY_TEST_DSN is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// The setup file is idempotent and keeps rows; each test wants a clean
	// database, so drop the service tables explicitly first.
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS feedback_flush_commits;
		DROP TABLE IF EXISTS proxy_source_fetch_state;
		DROP TABLE IF EXISTS source_stats_by_minute;
		DROP TABLE IF EXISTS proxies CASCADE;`); err != nil {
		t.Fatal(err)
	}
	schema, err := os.ReadFile("../../config/database_setup.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(schema)); err != nil {
		t.Fatal(err)
	}
	parsed, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	databaseConfig := config.DatabaseConfig{
		Host:           parsed.ConnConfig.Host,
		Port:           int(parsed.ConnConfig.Port),
		DBName:         parsed.ConnConfig.Database,
		User:           parsed.ConnConfig.User,
		Password:       parsed.ConnConfig.Password,
		MinConnections: 1,
		MaxConnections: 4,
		QueryTimeout:   15 * time.Second,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := storage.Open(ctx, storageOptions(databaseConfig), logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	cfg := &config.Config{Database: databaseConfig}
	cfg.Database.QueryTimeout = 15 * time.Second
	cfg.Validator.WindowMinutes = 30
	cfg.Validator.FailedBackoffMax = 24 * time.Hour
	return db, pool, cfg
}

func insertProxy(t *testing.T, db *storage.DB, ctx context.Context) int64 {
	t.Helper()
	if err := db.InsertProxies(ctx, []domain.Proxy{{Protocol: "http", IP: "192.0.2.55", Port: 8080}}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.GetNewProxiesToValidate(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("new proxies = %v, err = %v", rows, err)
	}
	return rows[0].ID
}

func validationRow(t *testing.T, pool *pgxpool.Pool, ctx context.Context, id int64) (int, *time.Time, bool, *time.Time) {
	t.Helper()
	var consecutive int
	var next *time.Time
	var active bool
	var lastValidated *time.Time
	err := pool.QueryRow(ctx, `
		SELECT consecutive_failures, next_validate_after, is_active, last_validated_at
		FROM proxies WHERE id = $1`, id).Scan(&consecutive, &next, &active, &lastValidated)
	if err != nil {
		t.Fatal(err)
	}
	return consecutive, next, active, lastValidated
}

func TestValidationBackoffFrozenWhileTargetQuorumUnhealthy(t *testing.T) {
	db, pool, cfg := testDatabase(t)
	ctx := context.Background()
	id := insertProxy(t, db, ctx)

	batch0 := time.Now()
	if err := db.CommitValidationFailures(ctx, batch0, 30, []int64{id}); err != nil {
		t.Fatal(err)
	}
	// A retried chunk must not advance the window counter twice.
	if err := db.CommitValidationFailures(ctx, batch0, 30, []int64{id}); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT validation_attempts_in_window FROM proxies WHERE id = $1`, id).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("validation_attempts_in_window = %d after a replayed chunk, want 1", attempts)
	}

	// Unhealthy quorum: the measurement is recorded, the schedule is frozen.
	if err := commitValidationSchedules(ctx, db, cfg, batch0, []int64{id}, false); err != nil {
		t.Fatal(err)
	}
	consecutive, next, active, lastValidated := validationRow(t, pool, ctx, id)
	if consecutive != 0 || next != nil {
		t.Fatalf("unhealthy quorum advanced the schedule: consecutive=%d next=%v", consecutive, next)
	}
	if active || lastValidated == nil {
		t.Fatalf("failure was not recorded as measured: active=%v last_validated=%v", active, lastValidated)
	}

	// Healthy quorum: the streak and backoff advance.
	batch1 := time.Now().Add(time.Second)
	if err := db.CommitValidationFailures(ctx, batch1, 30, []int64{id}); err != nil {
		t.Fatal(err)
	}
	if err := commitValidationSchedules(ctx, db, cfg, batch1, []int64{id}, true); err != nil {
		t.Fatal(err)
	}
	consecutive, next, _, _ = validationRow(t, pool, ctx, id)
	if consecutive != 1 {
		t.Fatalf("consecutive_failures = %d, want 1", consecutive)
	}
	assertBackoff(t, next, 30*time.Minute)

	// Re-applying the same batch is a no-op.
	if err := commitValidationSchedules(ctx, db, cfg, batch1, []int64{id}, true); err != nil {
		t.Fatal(err)
	}
	consecutive, next, _, _ = validationRow(t, pool, ctx, id)
	if consecutive != 1 {
		t.Fatalf("replayed healthy batch advanced the streak to %d", consecutive)
	}
	assertBackoff(t, next, 30*time.Minute)

	batch2 := time.Now().Add(31 * time.Minute)
	if err := db.CommitValidationFailures(ctx, batch2, 30, []int64{id}); err != nil {
		t.Fatal(err)
	}
	if err := commitValidationSchedules(ctx, db, cfg, batch2, []int64{id}, true); err != nil {
		t.Fatal(err)
	}
	consecutive, next, _, _ = validationRow(t, pool, ctx, id)
	if consecutive != 2 {
		t.Fatalf("consecutive_failures = %d, want 2", consecutive)
	}
	assertBackoff(t, next, 60*time.Minute)

	// The failed queue skips a row whose backoff has not expired.
	eligible, err := db.GetEligibleFailedProxies(ctx, 30, 5, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 0 {
		t.Fatalf("eligible failed proxies = %v while next_validate_after is in the future", eligible)
	}
	if _, err := pool.Exec(ctx, `UPDATE proxies SET next_validate_after = NOW() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	eligible, err = db.GetEligibleFailedProxies(ctx, 30, 5, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 1 || eligible[0].ID != id {
		t.Fatalf("eligible failed proxies = %v after backoff expiry, want the row", eligible)
	}
}

func assertBackoff(t *testing.T, next *time.Time, want time.Duration) {
	t.Helper()
	if next == nil {
		t.Fatalf("next_validate_after is NULL, want about %v", want)
	}
	delta := math.Abs(time.Until(*next).Seconds() - want.Seconds())
	if delta > 120 {
		t.Fatalf("next_validate_after is %v away, want about %v", time.Until(*next), want)
	}
}
