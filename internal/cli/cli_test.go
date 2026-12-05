package cli

import (
	"os"
	"path/filepath"
	"testing"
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
	want, err := filepath.Abs("custom.ini")
	if err != nil {
		t.Fatal(err)
	}
	if opts.config != want {
		t.Fatalf("config = %q, want %q", opts.config, want)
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
