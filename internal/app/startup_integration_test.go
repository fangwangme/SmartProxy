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
