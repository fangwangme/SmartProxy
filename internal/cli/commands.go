package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fangwangme/SmartProxy/internal/app"
	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/logging"
)

func logs(root string, opts options, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	logDir, err := config.ResolvePath(root, cfg.Logging.Dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	path := filepath.Join(logDir, cfg.Logging.BaseName+"_"+time.Now().Format("2006-01-02")+".log")
	file, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(stderr, "Log file not found: %s\n", path)
		return 1
	}
	defer file.Close()
	if opts.tailLines > 0 {
		if lines, err := lastLines(path, opts.tailLines); err == nil {
			for _, line := range lines {
				fmt.Fprintln(stdout, line)
			}
		}
	}
	if !logsFollow(opts) {
		return 0
	}
	offset, _ := file.Seek(0, io.SeekEnd)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	currentDay := time.Now().Format("2006-01-02")
	for {
		select {
		case <-signals:
			return 0
		case <-time.After(500 * time.Millisecond):
		}
		if day := time.Now().Format("2006-01-02"); day != currentDay {
			newPath := filepath.Join(logDir, cfg.Logging.BaseName+"_"+day+".log")
			if reopened, err := os.Open(newPath); err == nil {
				file.Close()
				file = reopened
				offset = 0
				currentDay = day
			}
		}
		if info, err := file.Stat(); err == nil && info.Size() > offset {
			reader := bufio.NewReader(file)
			if _, err := file.Seek(offset, io.SeekStart); err == nil {
				data, _ := io.ReadAll(reader)
				_, _ = stdout.Write(data)
				offset += int64(len(data))
			}
		}
	}
}

func lastLines(path string, count int) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	const block = 32 * 1024
	var collected []byte
	position := info.Size()
	for position > 0 && len(collected) < block*4 {
		readSize := int64(block)
		if position < readSize {
			readSize = position
		}
		position -= readSize
		buffer := make([]byte, readSize)
		if _, err := file.ReadAt(buffer, position); err != nil && err != io.EOF {
			return nil, err
		}
		collected = append(buffer, collected...)
		if strings.Count(string(collected), "\n") > count {
			break
		}
	}
	lines := strings.Split(strings.TrimRight(string(collected), "\n"), "\n")
	if len(lines) > count {
		lines = lines[len(lines)-count:]
	}
	return lines, nil
}

func endpointCommand(root string, opts options, endpoint string, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	payload, err := httpPostJSON(cfg.Server.Port, "/"+endpoint, 5*time.Second, 30*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "%s failed: %v\n", endpoint, err)
		return 1
	}
	if endpoint == "reload-sources" {
		if payload["status"] != "success" {
			fmt.Fprintln(stderr, "Reload failed or service returned an error")
			return 1
		}
		if details, ok := payload["details"].(map[string]any); ok {
			fmt.Fprintf(stdout, "Reload successful: Configuration and sources reloaded. (jobs +%d/-%d, %d source pool overrides)\n",
				detailCount(details["added_fetcher_jobs"]), detailCount(details["removed_fetcher_jobs"]),
				detailCount(details["source_pool_overrides"]))
			return 0
		}
		fmt.Fprintln(stdout, "Reload successful: Configuration and sources reloaded.")
		return 0
	}
	if payload["status"] != "success" {
		fmt.Fprintln(stderr, "Backup failed or service not responding")
		return 1
	}
	fmt.Fprintf(stdout, "Backup successful: %v sources, %v proxies\n", payload["sources"], payload["total_proxies"])
	return 0
}

func doctor(root string, opts options, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintf(stderr, "config: FAIL (%v)\n", err)
		return 1
	}
	if opts.noRestore {
		cfg.Backup.Path = config.NoRestorePath(cfg.Backup.Path)
	}
	fmt.Fprintln(stdout, "config: OK")
	drift := cfg.CheckDrift(config.ExamplePath(root))
	switch {
	case !drift.Checked:
		fmt.Fprintln(stdout, "config drift: example not readable")
	case len(drift.Missing) == 0 && len(drift.Unknown) == 0:
		fmt.Fprintln(stdout, "config drift: OK")
	default:
		for _, entry := range drift.Missing {
			fmt.Fprintf(stdout, "config drift: missing %s\n", entry)
		}
		for _, entry := range drift.Unknown {
			fmt.Fprintf(stdout, "config drift: unknown %s\n", entry)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Database.QueryTimeout)
	defer cancel()
	err = app.CheckDatabase(ctx, cfg.Database, discardLogger())
	if err != nil {
		fmt.Fprintf(stdout, "database: FAIL (%v)\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "database: OK (reachable, schema present)")

	exitCode := 0
	dist := filepath.Join(root, ".local", "dist", "index.html")
	if info, err := os.Stat(dist); err == nil && info.Mode().IsRegular() {
		fmt.Fprintln(stdout, "dashboard build: OK")
	} else {
		fmt.Fprintln(stdout, "dashboard build: MISSING (cd dashboard && bun run build)")
		exitCode = 1
	}

	if info, err := os.Stat(cfg.Backup.Path); err == nil {
		data, readErr := os.ReadFile(cfg.Backup.Path)
		if readErr == nil && json.Valid(data) {
			age := backupAgeAt(data, info.ModTime(), time.Now())
			fmt.Fprintf(stdout, "backup: OK (%s, %s old)\n", humanBytes(info.Size()), age.Round(time.Minute))
		} else {
			fmt.Fprintln(stdout, "backup: UNREADABLE")
			exitCode = 1
		}
	} else {
		fmt.Fprintln(stdout, "backup: not present (a fresh start begins at the prior)")
	}

	stderrPath := logging.StderrPath(cfg.Logging.Dir)
	if resolved, err := config.ResolvePath(root, cfg.Logging.Dir); err == nil {
		stderrPath = logging.StderrPath(resolved)
	}
	fmt.Fprintf(stdout, "stderr log: %s%s\n", stderrPath, fileSizeLabel(stderrPath))

	if listener, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.Server.Port)); err != nil {
		fmt.Fprintf(stdout, "port %d: IN USE\n", cfg.Server.Port)
		exitCode = 1
	} else {
		listener.Close()
		fmt.Fprintf(stdout, "port %d: available\n", cfg.Server.Port)
	}
	return exitCode
}

func migrateConfig(root string, opts options, stdout, stderr io.Writer) int {
	input := opts.config
	if !opts.configSet {
		input = filepath.Join(root, "config", "config.ini")
	}
	output := opts.output
	if output == "" {
		if strings.EqualFold(filepath.Ext(input), ".toml") {
			fmt.Fprintln(stderr, "config migrate: input is already TOML")
			return 1
		}
		output = strings.TrimSuffix(input, filepath.Ext(input)) + ".toml"
	}
	sections, keys, err := config.MigrateINI(input, output, root, opts.force)
	if err != nil {
		fmt.Fprintf(stderr, "config migrate failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Migrated %s -> %s (%d sections, %d keys)\n", input, output, sections, keys)
	return 0
}

// backupAgeAt prefers the snapshot timestamp the restore path checks; the
// file mtime is only a fallback for an unreadable timestamp.
func backupAgeAt(data []byte, mtime, now time.Time) time.Duration {
	var meta struct {
		Timestamp string `json:"timestamp"`
	}
	if err := json.Unmarshal(data, &meta); err == nil {
		if timestamp, err := time.Parse(time.RFC3339Nano, meta.Timestamp); err == nil {
			age := now.Sub(timestamp)
			if age < 0 {
				return 0
			}
			return age
		}
	}
	return now.Sub(mtime)
}

func fileSizeLabel(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return " (missing)"
	}
	return " (" + humanBytes(info.Size()) + ")"
}

func humanBytes(size int64) string {
	if size > 1<<20 {
		return fmt.Sprintf("%.1f MiB", float64(size)/(1<<20))
	}
	return fmt.Sprintf("%.1f KiB", float64(size)/(1<<10))
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func detailCount(value any) int {
	switch typed := value.(type) {
	case []any:
		return len(typed)
	case map[string]any:
		return len(typed)
	case float64:
		return int(typed)
	default:
		return 0
	}
}

func logsFollow(opts options) bool {
	// The v3.3.8 launcher followed the log by default. Keep that for a bare
	// `logs`; an explicit -n asks for a bounded tail instead.
	return opts.follow || !opts.tailSet
}
