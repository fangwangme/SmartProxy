//go:build integration

package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A v3.3.8 database is still reachable, but its queries would fail one by one
// after startup. New must refuse it before the service starts serving.
func TestNewRefusesADatabaseWithoutTheCurrentSchema(t *testing.T) {
	_, pool, cfg := testDatabase(t)
	if _, err := pool.Exec(context.Background(), `DROP TABLE feedback_flush_commits`); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	configPath := filepath.Join(root, "config.toml")
	body := fmt.Sprintf(`[database]
host = %q
port = %d
dbname = %q
user = %q
password = %q
`, cfg.Database.Host, cfg.Database.Port, cfg.Database.DBName,
		cfg.Database.User, cfg.Database.Password)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := New(context.Background(), root, configPath, "normal", logger)
	if err == nil || !strings.Contains(err.Error(), "config/database_setup.sql") {
		t.Fatalf("New error = %v, want a schema instruction", err)
	}
}

func TestCheckSchemaIgnoresTablesInOtherSchemas(t *testing.T) {
	db, pool, _ := testDatabase(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		DROP SCHEMA IF EXISTS schema_check_shadow CASCADE;
		CREATE SCHEMA schema_check_shadow;
		CREATE TABLE schema_check_shadow.proxies (
			consecutive_failures INT,
			next_validate_after TIMESTAMPTZ,
			last_seen_at TIMESTAMPTZ
		);
		CREATE TABLE schema_check_shadow.proxy_source_fetch_state ();
		CREATE TABLE schema_check_shadow.source_stats_by_minute ();
		CREATE TABLE schema_check_shadow.feedback_flush_commits ();`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS schema_check_shadow CASCADE`)
	})
	ok, err := db.CheckSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("CheckSchema counted tables from another schema")
	}
}

func TestInactiveProxyCleanupRespectsRetention(t *testing.T) {
	database, pool, _ := testDatabase(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO proxies (protocol, ip, port, is_active, last_validated_at, last_seen_at, created_at)
		VALUES
		('http', '192.0.2.10', 1, false, NOW() - INTERVAL '40 days', NOW() - INTERVAL '40 days', NOW() - INTERVAL '40 days'),
		('http', '192.0.2.11', 2, false, NOW() - INTERVAL '2 days', NOW() - INTERVAL '2 days', NOW() - INTERVAL '2 days'),
		('http', '192.0.2.12', 3, true, NOW() - INTERVAL '40 days', NOW() - INTERVAL '40 days', NOW() - INTERVAL '40 days')`); err != nil {
		t.Fatal(err)
	}
	removed, err := database.DeleteInactiveProxies(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want the one stale inactive row", removed)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM proxies`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("remaining rows = %d, want the recent inactive and the active row", remaining)
	}
}
