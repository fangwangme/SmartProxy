package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoArgumentsPrintsHelp(t *testing.T) {
	opts, err := parseArgs(nil, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if opts.command != "help" {
		t.Fatalf("command = %q, want help", opts.command)
	}
}

func TestServeIsExplicit(t *testing.T) {
	opts, err := parseArgs([]string{"serve", "--config", "custom.ini"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if opts.command != "serve" {
		t.Fatalf("command = %q, want serve", opts.command)
	}
	want := filepath.Join("/root", "custom.ini")
	if opts.config != want {
		t.Fatalf("config = %q, want %q", opts.config, want)
	}
}

func TestConfigMigrateParsesInputOutputAndForce(t *testing.T) {
	opts, err := parseArgs([]string{"config", "migrate", "--config", "legacy.ini", "--output", "new.toml", "--force"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if opts.command != "config-migrate" {
		t.Fatalf("command = %q, want config-migrate", opts.command)
	}
	if !opts.configSet || opts.config != filepath.Join("/root", "legacy.ini") {
		t.Fatalf("config = %q (set=%v)", opts.config, opts.configSet)
	}
	if opts.output != filepath.Join("/root", "new.toml") || !opts.force {
		t.Fatalf("output = %q force=%v", opts.output, opts.force)
	}
}

func TestServeAcceptsTheInternalReadyDescriptor(t *testing.T) {
	opts, err := parseArgs([]string{"serve", "--ready-fd=3"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if opts.readyFD != 3 {
		t.Fatalf("readyFD = %d, want 3", opts.readyFD)
	}
	opts, err = parseArgs([]string{"serve", "--ready-fd", "4"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if opts.readyFD != 4 {
		t.Fatalf("readyFD = %d, want 4", opts.readyFD)
	}
	if _, err := parseArgs([]string{"serve", "--ready-fd", "2"}, "/root"); err == nil {
		t.Fatal("descriptor 2 must be refused")
	}
}

func TestFindRootWalksUpFromTheExecutable(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, ".local", "bin")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := findRoot(nested)
	if !ok || got != root {
		t.Fatalf("findRoot(%q) = %q, %v; want %q, true", nested, got, ok, root)
	}
}

func TestDetailCountHandlesArrayAndObjectDetails(t *testing.T) {
	if got := detailCount([]any{"a", "b"}); got != 2 {
		t.Fatalf("array count = %d", got)
	}
	if got := detailCount(map[string]any{"a": 1}); got != 1 {
		t.Fatalf("object count = %d", got)
	}
	if got := detailCount(float64(3)); got != 3 {
		t.Fatalf("numeric count = %d", got)
	}
}

func TestLogsDefaultsToFollowUnlessALineCountIsGiven(t *testing.T) {
	opts, err := parseArgs([]string{"logs"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if !logsFollow(opts) {
		t.Fatal("bare logs should follow, as the v3.3.8 launcher did")
	}
	opts, err = parseArgs([]string{"logs", "-n", "5"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if logsFollow(opts) {
		t.Fatal("logs -n should print a bounded tail and exit")
	}
	opts, err = parseArgs([]string{"logs", "-n", "5", "-f"}, "/root")
	if err != nil {
		t.Fatal(err)
	}
	if !logsFollow(opts) {
		t.Fatal("logs -n -f should follow")
	}
}

func TestStatusNotRunningIsInformational(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config", "config.toml")
	if err := os.WriteFile(configPath, []byte("[server]\nport = 65534\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code := status(root, options{config: configPath}, &out, io.Discard); code != 0 {
		t.Fatalf("status with no process = %d, want 0: %s", code, out.String())
	}
	if err := os.WriteFile(filepath.Join(root, ".smart_proxy.pid"), []byte("99999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := status(root, options{config: configPath}, &out, io.Discard); code != 0 {
		t.Fatalf("status with a stale PID = %d, want 0", code)
	}
	if _, err := os.Stat(filepath.Join(root, ".smart_proxy.pid")); !os.IsNotExist(err) {
		t.Fatalf("stale PID file was not removed: %v", err)
	}
}

func TestBackupAgePrefersTheSnapshotTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	data := []byte(`{"timestamp":"2026-12-06T10:00:00Z"}`)
	if got := backupAgeAt(data, now.Add(-time.Minute), now); got != 2*time.Hour {
		t.Fatalf("backup age = %v, want the snapshot timestamp age", got)
	}
	if got := backupAgeAt([]byte(`{}`), now.Add(-3*time.Hour), now); got != 3*time.Hour {
		t.Fatalf("fallback age = %v, want the file mtime age", got)
	}
}
