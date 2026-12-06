package config

import (
	"os"
	"path/filepath"
	"slices"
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

func exampleConfig(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "config", "config.example.toml")
}

func TestExampleConfigLoadsAndDriftIsClean(t *testing.T) {
	root := repoRoot(t)
	cfg, err := Load(exampleConfig(t), root)
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	drift := cfg.CheckDrift(exampleConfig(t))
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
	if len(cfg.Sources.Predefined) != 2 || cfg.Sources.Predefined[1] != "insolvencydirect" {
		t.Fatalf("predefined_sources = %v", cfg.Sources.Predefined)
	}
}

func TestPoolOverrideRejectsUnknownSource(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(source) + "\n[source_pool.misspelt]\ncandidate_pool_size = 10\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected a source_pool section for an unknown source to fail")
	}
}

func TestPoolOverrideRejectsUnknownKey(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(source) + "\n[source_pool.default]\nselection_strategy = \"uniform\"\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected a non-pool-shape key in an override section to fail")
	}
}

func TestPoolOverrideSupportsSocks(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := string(source) + "\n[source_pool.default]\nsupports_socks = false\n"
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SourcePool.SupportsSocks {
		t.Fatal("global supports_socks default = false, want true")
	}
	override, ok := cfg.SourcePool.Overrides["default"]
	if !ok || override.SupportsSocks == nil || *override.SupportsSocks {
		t.Fatalf("default supports_socks override = %+v, want false", override)
	}
}

func TestCandidatePoolSizeMustBePositive(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "candidate_pool_size = 300", "candidate_pool_size = 0", 1)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected candidate_pool_size = 0 to fail")
	}
}

func TestDriftReportsAWholeUnknownSection(t *testing.T) {
	dir := t.TempDir()
	example := filepath.Join(dir, "config.example.toml")
	if err := os.WriteFile(example, []byte("[server]\nport = 6942\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(live, []byte("[servre]\nport = 6942\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(live, dir)
	if err != nil {
		t.Fatal(err)
	}
	drift := cfg.CheckDrift(example)
	if !slices.Contains(drift.Unknown, "[servre] (entire section)") {
		t.Fatalf("unknown = %v, want the misspelled section", drift.Unknown)
	}
	if !slices.Contains(drift.Missing, "[server] (entire section)") {
		t.Fatalf("missing = %v, want the absent server section", drift.Missing)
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
host = "db.internal"
port = 5432
dbname = "proxy_db"
user = "production_user"
password = "production_password"
`
	if err := os.WriteFile(filepath.Join(main, "config", "config.toml"), []byte(production), 0o644); err != nil {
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

func TestParseTOMLFlattensNestedTablesAndArrays(t *testing.T) {
	doc, err := ParseTOML([]byte(`[server]
port = 1
enabled = true
[sources]
predefined_sources = ["default", "insolvencydirect"]
[validator]
validation_targets = ["https://example.com/get?values=1,2"]
[source_pool.fanqie]
candidate_pool_size = 2000
softmax_temperature = 30.5
`))
	if err != nil {
		t.Fatal(err)
	}
	if port, _ := doc.Get("server", "port"); port != "1" {
		t.Fatalf("port = %q, want 1", port)
	}
	if enabled, _ := doc.Get("server", "enabled"); enabled != "true" {
		t.Fatalf("enabled = %q, want true", enabled)
	}
	if sources, _ := doc.Get("sources", "predefined_sources"); sources != "default, insolvencydirect" {
		t.Fatalf("predefined_sources = %q", sources)
	}
	if size, _ := doc.Get("source_pool.fanqie", "candidate_pool_size"); size != "2000" {
		t.Fatalf("fanqie candidate_pool_size = %q, want 2000", size)
	}
	if temp, _ := doc.Get("source_pool.fanqie", "softmax_temperature"); temp != "30.5" {
		t.Fatalf("fanqie softmax_temperature = %q, want 30.5", temp)
	}
	targets, ok := doc.List("validator", "validation_targets")
	if !ok || len(targets) != 1 || targets[0] != "https://example.com/get?values=1,2" {
		t.Fatalf("validation_targets = %v (ok=%v), want one element with its comma intact", targets, ok)
	}
}

func TestLoadKeepsCommasInsideTOMLArrayElements(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := "[validator]\nvalidation_targets = [\"https://example.com/get?values=1,2\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Validator.Targets) != 1 || cfg.Validator.Targets[0] != "https://example.com/get?values=1,2" {
		t.Fatalf("validation targets = %v, want one element with its comma intact", cfg.Validator.Targets)
	}
}

func TestLoadRejectsALegacyINI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.ini")
	if err := os.WriteFile(path, []byte("[server]\nport = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path, repoRoot(t))
	if err == nil || !strings.Contains(err.Error(), "config migrate") {
		t.Fatalf("Load(INI) error = %v, want a migration instruction", err)
	}
}

func TestMissingTOMLPointsAtTheLegacyFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.ini"), []byte("[server]\nport = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(filepath.Join(dir, "config.toml"), dir)
	if err == nil || !strings.Contains(err.Error(), "config migrate") {
		t.Fatalf("missing TOML error = %v, want the migration instruction", err)
	}
}

func TestMigrateINIRoundTrip(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "config.ini")
	body := `[server]
port = 6942
enabled = yes

[database]
password = 0012

[sources]
predefined_sources = default, insolvencydirect

[source_pool.default]
candidate_pool_size = 10
`
	if err := os.WriteFile(input, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "config.toml")
	sections, keys, err := MigrateINI(input, output, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if sections != 4 || keys != 5 {
		t.Fatalf("sections/keys = %d/%d, want 4/5", sections, keys)
	}
	doc, err := LoadTOML(output)
	if err != nil {
		t.Fatal(err)
	}
	if port, _ := doc.Get("server", "port"); port != "6942" {
		t.Fatalf("port = %q", port)
	}
	if enabled, _ := doc.Get("server", "enabled"); enabled != "yes" {
		t.Fatalf("enabled = %q", enabled)
	}
	if password, _ := doc.Get("database", "password"); password != "0012" {
		t.Fatalf("password = %q, want leading zeros preserved", password)
	}
	if sources, _ := doc.Get("sources", "predefined_sources"); sources != "default, insolvencydirect" {
		t.Fatalf("predefined_sources = %q", sources)
	}
	if size, _ := doc.Get("source_pool.default", "candidate_pool_size"); size != "10" {
		t.Fatalf("source_pool.default candidate_pool_size = %q", size)
	}
	if _, _, err := MigrateINI(input, output, dir, false); err == nil {
		t.Fatal("expected a second migration without --force to fail")
	}
	if _, _, err := MigrateINI(input, output, dir, true); err != nil {
		t.Fatalf("forced migration: %v", err)
	}
}

func TestMigrateINIValidatesBeforeReplacingTheOutput(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "config.ini")
	if err := os.WriteFile(input, []byte("[server]\nport = not-a-number\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(output, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := MigrateINI(input, output, dir, true); err == nil {
		t.Fatal("a migration that fails typed validation reported success")
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep me\n" {
		t.Fatalf("failed migration replaced the output with %q", data)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "config.toml.*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("failed migration left temporary files: %v", matches)
	}
}

func TestProductionTargetUsesTheDatabaseDefault(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	production := "[database]\nhost = \"localhost\"\nport = 5432\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.toml"), []byte(production), 0o644); err != nil {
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
	production := "[database]\nhost = \"localhost\"\nport = 5432\ndbname = \"proxy_db\"\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.toml"), []byte(production), 0o644); err != nil {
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

func TestProductionTargetRefusesUnmigratedMainConfig(t *testing.T) {
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(main, "config", "config.ini"), []byte("[database]\nhost = localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "branch")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{TestVersion: true, Root: worktree}
	if err := cfg.CheckProductionTarget(); err == nil {
		t.Fatal("expected an unmigrated main config to be refused")
	}
}

func TestLogRetentionMustBePositive(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "log_retention_days = 3", "log_retention_days = 0", 1)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, repoRoot(t)); err == nil {
		t.Fatal("expected log_retention_days = 0 to fail")
	}
}

func TestLogRetentionFallsBackToThreeDays(t *testing.T) {
	source, err := os.ReadFile(exampleConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(source), "log_retention_days = 3\n", "", 1)
	path := filepath.Join(t.TempDir(), "config.toml")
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
	production := "[database]\nhost = \"2001:db8::1\"\nport = 5432\ndbname = \"proxy_db\"\n"
	if err := os.WriteFile(filepath.Join(main, "config", "config.toml"), []byte(production), 0o644); err != nil {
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
