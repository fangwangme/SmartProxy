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

	"github.com/fangwangme/SmartProxy/internal/config"
)

func TestReloadKeepsTheNoRestoreBackupPath(t *testing.T) {
	_, _, cfg := testDatabase(t)
	root := t.TempDir()
	backupPath := filepath.Join(root, "backup.json")
	configPath := filepath.Join(root, "config.toml")
	body := fmt.Sprintf(`[database]
host = %q
port = %d
dbname = %q
user = %q
password = %q
min_connections = 1
max_connections = 4

[backup]
stats_backup_enabled = true
stats_backup_path = %q
`, cfg.Database.Host, cfg.Database.Port, cfg.Database.DBName,
		cfg.Database.User, cfg.Database.Password, backupPath)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app, err := New(context.Background(), root, configPath, "no-restore", logger)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if got, want := app.Config().Backup.Path, config.NoRestorePath(backupPath); got != want {
		t.Fatalf("startup backup path = %q, want %q", got, want)
	}
	beforeFetcher := app.currentFetcher()
	details, err := app.Reload(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	added, ok := details["added_fetcher_jobs"].([]string)
	if !ok || added == nil {
		t.Fatalf("added_fetcher_jobs = %#v, want a non-nil empty slice", details["added_fetcher_jobs"])
	}
	if app.currentFetcher() == beforeFetcher {
		t.Fatal("reload did not rebuild the fetcher")
	}
	if got, want := app.Config().Backup.Path, config.NoRestorePath(backupPath); got != want {
		t.Fatalf("reloaded backup path = %q, want %q", got, want)
	}
	if !strings.Contains(app.Config().Backup.Path, ".no-restore.json") {
		t.Fatalf("reloaded backup path lost the no-restore marker: %q", app.Config().Backup.Path)
	}
}
