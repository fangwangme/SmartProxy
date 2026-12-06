//go:build integration

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// TestRunWritesBackupWhenContextIsAlreadyCancelled guards the shutdown
// deadline: the serving context is the signal context, so deriving the final
// backup from it makes the backup fail with "context canceled".
func TestRunWritesBackupWhenContextIsAlreadyCancelled(t *testing.T) {
	_, _, cfg := testDatabase(t)
	root := t.TempDir()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	backupPath := filepath.Join(root, "backup.json")
	configPath := filepath.Join(root, "config.toml")
	body := fmt.Sprintf(`[server]
port = %d
shutdown_deadline_seconds = 5
connection_limit = 10

[database]
host = %q
port = %d
dbname = %q
user = %q
password = %q
min_connections = 1
max_connections = 4

[backup]
stats_backup_enabled = true
stats_backup_interval_seconds = 3600
stats_backup_path = %q
`, port, cfg.Database.Host, cfg.Database.Port, cfg.Database.DBName,
		cfg.Database.User, cfg.Database.Password, backupPath)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := Run(ctx, RunOptions{Root: root, ConfigPath: configPath, RestoreMode: "normal"}, logger); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("shutdown did not write a backup: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatalf("backup is not JSON: %v", err)
	}
	if _, ok := snapshot["source_stats"]; !ok {
		t.Fatalf("backup has no source_stats: %v", snapshot)
	}

	listener, err = net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("server left the port bound after an immediate shutdown: %v", err)
	}
	listener.Close()
}
