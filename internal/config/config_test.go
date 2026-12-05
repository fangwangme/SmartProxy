package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestExampleConfigLoadsAndDriftIsClean(t *testing.T) {
	root := repoRoot(t)
	cfg, err := Load(filepath.Join(root, "config", "config.example.ini"), root)
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	drift := cfg.CheckDrift(filepath.Join(root, "config", "config.example.ini"))
	if !drift.Checked {
		t.Fatal("drift check did not run")
	}
	if len(drift.Missing) > 0 || len(drift.Unknown) > 0 {
		t.Fatalf("example config drifts from itself: missing=%v unknown=%v", drift.Missing, drift.Unknown)
	}
	if cfg.Validator.Workers != 200 {
		t.Fatalf("validation_workers default = %d, want 200", cfg.Validator.Workers)
	}
	if cfg.Validator.SupplementThreshold != 500 {
		t.Fatalf("validation_supplement_threshold default = %d, want 500", cfg.Validator.SupplementThreshold)
	}
	if cfg.Backup.Interval.Minutes() != 5 {
		t.Fatalf("stats_backup_interval_seconds default = %v, want 5m", cfg.Backup.Interval)
	}
	if cfg.Logging.RetentionDays != 3 {
		t.Fatalf("log_retention_days = %d, want 3", cfg.Logging.RetentionDays)
	}
	if !strings.HasPrefix(cfg.Validator.Targets[0], "https://") {
		t.Fatalf("validation target = %q, want https", cfg.Validator.Targets[0])
	}
}

func TestPoolOverrideRejectsUnknownSource(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "config.example.ini"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(source) + "\n[source_pool.misspelt]\ncandidate_pool_size = 10\n"
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected a source_pool section for an unknown source to fail")
	}
}

func TestPoolOverrideRejectsUnknownKey(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "config.example.ini"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(source) + "\n[source_pool.default]\nselection_strategy = uniform\n"
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected a non-pool-shape key in an override section to fail")
	}
}

func TestCandidatePoolSizeMustBePositive(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "config.example.ini"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "candidate_pool_size = 300", "candidate_pool_size = 0", 1)
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected candidate_pool_size = 0 to fail")
	}
}

func TestNoRestorePath(t *testing.T) {
	got := NoRestorePath("/tmp/data/proxy_stats_backup.json")
	want := "/tmp/data/proxy_stats_backup.no-restore.json"
	if got != want {
		t.Fatalf("NoRestorePath = %q, want %q", got, want)
	}
}

func TestWorktreeRunRefusesTheProductionDatabaseTarget(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	production := `[database]
host = db.internal
port = 5432
dbname = proxy_db
user = production_user
password = production_password
`
	if err := os.WriteFile(filepath.Join(main, "config", "config.ini"), []byte(production), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	gitFile := "gitdir: " + filepath.Join(main, ".git", "worktrees", "branch") + "\n"
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte(gitFile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TestVersion: true, Root: worktree}
	cfg.Database.Host = "db.internal"
	cfg.Database.Port = 5432
	cfg.Database.DBName = "proxy_db"
	if err := cfg.CheckProductionTarget(); err == nil {
		t.Fatal("expected the production database target to be refused")
	}
	cfg.Database.DBName = "smartproxy_test"
	if err := cfg.CheckProductionTarget(); err != nil {
		t.Fatalf("a different database target was refused: %v", err)
	}
}

func TestParseINIAcceptsIndentedCommentsAndBlankLines(t *testing.T) {
	ini, err := ParseINI([]byte("[server]\n  # indented comment\n\nport = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if port, _ := ini.Get("server", "port"); port != "1" {
		t.Fatalf("port = %q, want 1", port)
	}
}

func TestProductionTargetUsesTheDatabaseDefault(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	production := "[database]\nhost = localhost\nport = 5432\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.ini"), []byte(production), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "branch")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TestVersion: true, Root: worktree}
	cfg.Database.Host = "localhost"
	cfg.Database.Port = 5432
	cfg.Database.DBName = DefaultDBName
	if err := cfg.CheckProductionTarget(); err == nil {
		t.Fatal("expected the production database default to be refused")
	}
}

func TestProductionTargetTreatsLoopbackAliasesAsEqual(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	production := "[database]\nhost = localhost\nport = 5432\ndbname = proxy_db\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.ini"), []byte(production), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "branch")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TestVersion: true, Root: worktree}
	cfg.Database.Host = "127.0.0.1"
	cfg.Database.Port = 5432
	cfg.Database.DBName = "proxy_db"
	if err := cfg.CheckProductionTarget(); err == nil {
		t.Fatal("expected the loopback alias of the production database to be refused")
	}
}

func TestLogRetentionMustBePositive(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "config.example.ini"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "log_retention_days = 3", "log_retention_days = 0", 1)
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected log_retention_days = 0 to fail")
	}
}

func TestLogRetentionFallsBackToThreeDays(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repoRoot(t), "config", "config.example.ini"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "log_retention_days = 3\n", "", 1)
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Logging.RetentionDays != 3 {
		t.Fatalf("log_retention_days = %d, want 3", cfg.Logging.RetentionDays)
	}
}

func TestResolvePathUsesTheProjectRootForRelativePaths(t *testing.T) {
	root := t.TempDir()
	got, err := ResolvePath(root, "./data/backup.json")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "data", "backup.json")
	if got != want {
		t.Fatalf("ResolvePath = %q, want %q", got, want)
	}
	absolute := filepath.Join(t.TempDir(), "backup.json")
	got, err = ResolvePath(root, absolute)
	if err != nil {
		t.Fatal(err)
	}
	if got != absolute {
		t.Fatalf("absolute path changed: %q -> %q", absolute, got)
	}
}

func TestProductionTargetCanonicalizesEquivalentIPv6Hosts(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	production := "[database]\nhost = 2001:db8::1\nport = 5432\ndbname = proxy_db\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.ini"), []byte(production), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "branch")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TestVersion: true, Root: worktree}
	cfg.Database.Host = "2001:DB8::1"
	cfg.Database.Port = 5432
	cfg.Database.DBName = "proxy_db"
	if err := cfg.CheckProductionTarget(); err == nil {
		t.Fatal("expected an equivalent IPv6 production host to be refused")
	}
}
