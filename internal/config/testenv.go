package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// IsTestVersion reports whether this checkout is a git worktree. That is the
// marker docs/specs/service-runtime.md section 12 defines, and it needs no
// config key.
func IsTestVersion(root string) bool {
	info, err := os.Lstat(filepath.Join(root, ".git"))
	return err == nil && info.Mode().IsRegular()
}

// MainCheckoutRoot resolves the checkout a worktree was branched from. It
// returns "" when root is not a worktree.
func MainCheckoutRoot(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return "", nil
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", fmt.Errorf("unrecognised .git file in %s", root)
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(root, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	// <main>/.git/worktrees/<name> -> <main>
	gitDir := filepath.Dir(filepath.Dir(gitdir))
	if filepath.Base(gitDir) != ".git" {
		return "", nil
	}
	return filepath.Dir(gitDir), nil
}

// ProductionTarget reads the main checkout's database target, if it exists.
func ProductionTarget(root string) (*Target, error) {
	mainRoot, err := MainCheckoutRoot(root)
	if err != nil || mainRoot == "" {
		return nil, err
	}
	path := DefaultPath(mainRoot)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// A worktree must not run against a production database whose target
		// cannot be checked. During the TOML cutover the main checkout may
		// still have only the legacy file; refuse until it is migrated.
		if _, legacyErr := os.Stat(filepath.Join(mainRoot, "config", "config.ini")); legacyErr == nil {
			return nil, fmt.Errorf("main checkout still uses config/config.ini; run `smartproxy config migrate` there before running this worktree")
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	doc, err := ParseTOML(data)
	if err != nil {
		return nil, fmt.Errorf("parse production config %s: %w", path, err)
	}
	host, _ := doc.Get("database", "host")
	portRaw, _ := doc.Get("database", "port")
	dbname, _ := doc.Get("database", "dbname")
	if strings.TrimSpace(dbname) == "" {
		dbname = DefaultDBName
	}
	port := 5432
	if portRaw != "" {
		value, err := strconv.Atoi(strings.TrimSpace(portRaw))
		if err != nil {
			return nil, fmt.Errorf("parse production config %s: invalid database port", path)
		}
		port = value
	}
	if host == "" {
		host = "localhost"
	}
	return &Target{Host: host, Port: port, DBName: dbname}, nil
}

// CheckProductionTarget refuses a test run that points at the production
// database.
func (c *Config) CheckProductionTarget() error {
	if !c.TestVersion {
		return nil
	}
	production, err := ProductionTarget(c.Root)
	if err != nil {
		return fmt.Errorf("refusing to start: cannot resolve the main checkout's database target: %w", err)
	}
	if production == nil {
		return nil
	}
	mine := c.Database.Target()
	if sameTarget(mine, *production) {
		return fmt.Errorf("refusing to start: test database target %s:%d/%s matches the production config",
			mine.Host, mine.Port, mine.DBName)
	}
	return nil
}

func sameTarget(a, b Target) bool {
	return sameHost(a.Host, b.Host) && a.Port == b.Port && a.DBName == b.DBName
}

func sameHost(left, right string) bool {
	return normalizedHost(left) == normalizedHost(right)
}

func normalizedHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if ip.IsLoopback() {
			return "loopback"
		}
		return ip.String()
	}
	if host == "localhost" {
		return "loopback"
	}
	return host
}
