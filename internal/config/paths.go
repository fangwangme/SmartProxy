package config

import (
	"os"
	"path/filepath"
	"strings"
)

// DefaultPath is the checkout's config file. TOML is the only supported
// runtime format; the legacy INI file is read only by `config migrate`.
func DefaultPath(root string) string {
	return filepath.Join(root, "config", "config.toml")
}

// ExamplePath is the tracked reference config in the same format.
func ExamplePath(root string) string {
	return filepath.Join(root, "config", "config.example.toml")
}

// ResolvePath resolves a config path against the project root, expanding "~".
func ResolvePath(root, raw string) (string, error) {
	path := raw
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return filepath.Abs(path)
}

// NoRestorePath returns the isolated sibling path written in --no-restore mode.
func NoRestorePath(path string) string {
	ext := filepath.Ext(path)
	if ext == "" {
		ext = ".json"
	}
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return filepath.Join(filepath.Dir(path), base+".no-restore"+ext)
}

// IsTestVersion reports whether this checkout is a git worktree. That is the
// marker docs/specs/service-runtime.md section 12 defines, and it needs no
// config key.
