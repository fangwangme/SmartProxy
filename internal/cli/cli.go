// Package cli implements the built-in command line.
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fangwangme/SmartProxy/internal/api"
	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/logging"
	"github.com/fangwangme/SmartProxy/internal/manager"
	"github.com/fangwangme/SmartProxy/internal/storage"
	"github.com/fangwangme/SmartProxy/internal/version"
)

type options struct {
	command   string
	config    string
	debug     bool
	noRestore bool
	tailLines int
	follow    bool
}

// Run parses arguments and executes one command, returning the process exit
// code.
func Run(args []string, stdout, stderr io.Writer) int {
	root := projectRoot()
	opts, err := parseArgs(args, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	restoreMode := "normal"
	if opts.noRestore {
		restoreMode = "no-restore"
	}
	switch opts.command {
	case "serve":
		return serve(root, opts, restoreMode, stderr)
	case "start":
		return start(root, opts, restoreMode, stdout, stderr)
	case "stop":
		return stop(root, opts, stdout, stderr)
	case "restart":
		if code := stop(root, opts, stdout, stderr); code != 0 {
			return code
		}
		return start(root, opts, restoreMode, stdout, stderr)
	case "status":
		return status(root, opts, stdout, stderr)
	case "logs":
		return logs(root, opts, stdout, stderr)
	case "backup":
		return endpointCommand(root, opts, "backup-stats", stdout, stderr)
	case "reload":
		return endpointCommand(root, opts, "reload-sources", stdout, stderr)
	case "doctor":
		return doctor(root, opts, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, version.Display(config.IsTestVersion(root)))
		return 0
	case "help", "-h", "--help":
		printHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "Unknown command: %s\nRun 'smartproxy help' for usage.\n", opts.command)
		return 2
	}
}

func parseArgs(args []string, root string) (options, error) {
	opts := options{command: "serve", tailLines: 20, config: filepath.Join(root, "config", "config.ini")}
	commandSet := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--config":
			if index+1 >= len(args) {
				return opts, errors.New("--config requires a path")
			}
			index++
			opts.config = args[index]
		case strings.HasPrefix(arg, "--config="):
			opts.config = strings.TrimPrefix(arg, "--config=")
		case arg == "--debug":
			opts.debug = true
		case arg == "--no-restore":
			opts.noRestore = true
		case arg == "-f" || arg == "--follow":
			opts.follow = true
		case arg == "-n" || arg == "--lines":
			if index+1 >= len(args) {
				return opts, errors.New("-n requires a line count")
			}
			index++
			value, err := strconv.Atoi(args[index])
			if err != nil || value < 0 {
				return opts, errors.New("-n must be a non-negative integer")
			}
			opts.tailLines = value
		case arg == "-h" || arg == "--help":
			opts.command = "help"
		case strings.HasPrefix(arg, "-"):
			return opts, fmt.Errorf("unknown flag: %s", arg)
		default:
			if commandSet {
				return opts, fmt.Errorf("unexpected argument: %s", arg)
			}
			opts.command = arg
			commandSet = true
		}
	}
	if abs, err := filepath.Abs(opts.config); err == nil {
		opts.config = abs
	}
	return opts, nil
}

func projectRoot() string {
	if env := os.Getenv("SMARTPROXY_ROOT"); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
	}
	executable, err := os.Executable()
	if err == nil {
		executable, _ = filepath.EvalSymlinks(executable)
		dir := filepath.Dir(executable)
		if filepath.Base(dir) == "bin" && filepath.Base(filepath.Dir(dir)) == ".local" {
			return filepath.Dir(filepath.Dir(dir))
		}
	}
	cwd, _ := os.Getwd()
	return cwd
}

func loadConfig(opts options, root string) (*config.Config, error) {
	return config.Load(opts.config, root)
}

func serve(root string, opts options, restoreMode string, stderr io.Writer) int {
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
	interactive := false
	if info, err := os.Stderr.Stat(); err == nil {
		interactive = info.Mode()&os.ModeCharDevice != 0
	}
	logger, sink, err := logging.New(logDir, cfg.Logging.BaseName, opts.debug, interactive)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer sink.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, err := manager.New(ctx, root, opts.config, restoreMode, logger)
	if err != nil {
		logger.Error("startup failed", "error", err)
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := m.Start(ctx); err != nil {
		logger.Error("startup failed", "error", err)
		m.Close()
		return 1
	}
	server := api.New(m, filepath.Join(root, ".local", "dist"), logger)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.ListenAndServe(cfg.Server.Port, cfg.Server.ConnectionLimit)
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	exitCode := 0
	select {
	case received := <-signals:
		logger.Info("shutdown signal received", "signal", received.String())
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server stopped", "error", err)
			exitCode = 1
		}
	}

	shutdownStarted := time.Now()
	deadline := shutdownStarted.Add(cfg.Server.ShutdownDeadline)
	reserve := 0.4 * cfg.Server.ShutdownDeadline.Seconds()
	if reserve < 1 {
		reserve = 1
	}
	if reserve > 8 {
		reserve = 8
	}
	drainDeadline := deadline.Add(-time.Duration(reserve * float64(time.Second)))
	drainCtx, drainCancel := context.WithDeadline(ctx, drainDeadline)
	logger.Info("shutdown: draining http", "deadline_s", cfg.Server.ShutdownDeadline.Seconds())
	if err := server.Shutdown(drainCtx); err != nil {
		logger.Warn("http drain deadline reached; closing remaining connections", "error", err)
		server.Close()
	}
	server.WaitInflight(drainCtx)
	drainCancel()
	m.StopScheduler(ctx, drainDeadline)
	logger.Info("shutdown: writing persistence")
	m.ShutdownPersistence(ctx, deadline)
	m.Close()
	logger.Info("shutdown complete", "duration_s", time.Since(shutdownStarted).Seconds())
	return exitCode
}

func start(root string, opts options, restoreMode string, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	pidPath := filepath.Join(root, ".smart_proxy.pid")
	if data, err := os.ReadFile(pidPath); err == nil {
		pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		if pid > 0 && processAlive(pid) {
			if ownedByBinary(pid) {
				fmt.Fprintf(stdout, "SmartProxy is already running (PID: %d)\n", pid)
				return 1
			}
			fmt.Fprintln(stderr, "PID file refers to another process; refusing to signal or overwrite it.")
			return 1
		}
		_ = os.Remove(pidPath)
	}
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	logDir, err := config.ResolvePath(root, cfg.Logging.Dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	stderrPath := logging.StderrPath(logDir)
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer stderrFile.Close()
	childArgs := []string{"serve", "--config", opts.config}
	if opts.debug {
		childArgs = append(childArgs, "--debug")
	}
	if restoreMode == "no-restore" {
		childArgs = append(childArgs, "--no-restore")
	}
	command := exec.Command(executable, childArgs...)
	command.Stdout = stderrFile
	command.Stderr = stderrFile
	command.Stdin = nil
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	pid := command.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	url := fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
	live := false
	for attempt := 0; attempt < 50; attempt++ {
		if !processAlive(pid) {
			break
		}
		if healthCheck(cfg.Server.Port) {
			live = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !live {
		fmt.Fprintf(stderr, "Failed to start SmartProxy. Check log: %s\n", stderrPath)
		if processAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
			for i := 0; i < 20 && processAlive(pid); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if processAlive(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = os.Remove(pidPath)
		return 1
	}
	fmt.Fprintf(stdout, "SmartProxy started with PID %d\nURL: %s\nLog: %s\nStderr: %s\n",
		pid, url, filepath.Join(logDir, cfg.Logging.BaseName+"_"+time.Now().Format("2006-01-02")+".log"), stderrPath)
	return 0
}

func stop(root string, opts options, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	deadline := 20 * time.Second
	if err == nil {
		deadline = cfg.Server.ShutdownDeadline
	}
	pidPath := filepath.Join(root, ".smart_proxy.pid")
	data, err := os.ReadFile(pidPath)
	if err != nil {
		fmt.Fprintln(stdout, "SmartProxy is not running (no PID file found).")
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		_ = os.Remove(pidPath)
		fmt.Fprintln(stdout, "SmartProxy is not running.")
		return 0
	}
	if !processAlive(pid) {
		_ = os.Remove(pidPath)
		fmt.Fprintln(stdout, "SmartProxy process not found. Cleaning up stale PID file.")
		return 0
	}
	if !ownedByBinary(pid) {
		fmt.Fprintln(stderr, "PID file refers to another process; refusing to signal it.")
		return 1
	}
	fmt.Fprintf(stdout, "Stopping SmartProxy (PID: %d)...\n", pid)
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	waitUntil := time.Now().Add(deadline + 2*time.Second)
	for time.Now().Before(waitUntil) && processAlive(pid) {
		time.Sleep(200 * time.Millisecond)
	}
	if processAlive(pid) {
		if !ownedByBinary(pid) {
			fmt.Fprintln(stderr, "PID was reused by another process; refusing to signal it.")
			return 1
		}
		fmt.Fprintln(stdout, "Force killing...")
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	_ = os.Remove(pidPath)
	fmt.Fprintln(stdout, "SmartProxy stopped.")
	return 0
}

func status(root string, opts options, stdout, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	pidPath := filepath.Join(root, ".smart_proxy.pid")
	data, err := os.ReadFile(pidPath)
	if err != nil {
		fmt.Fprintln(stdout, "SmartProxy is not running.")
		return 1
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if pid <= 0 || !processAlive(pid) || !ownedByBinary(pid) {
		fmt.Fprintln(stdout, "SmartProxy is not running.")
		_ = os.Remove(pidPath)
		return 1
	}
	logDir, _ := config.ResolvePath(root, cfg.Logging.Dir)
	fmt.Fprintf(stdout, "SmartProxy is running (PID: %d)\n", pid)
	fmt.Fprintf(stdout, "URL: http://localhost:%d\n", cfg.Server.Port)
	fmt.Fprintf(stdout, "Uptime: %s\n", processUptime(pid))
	fmt.Fprintf(stdout, "Log: %s\n", filepath.Join(logDir, cfg.Logging.BaseName+"_"+time.Now().Format("2006-01-02")+".log"))
	fmt.Fprintf(stdout, "Stderr: %s%s\n", logging.StderrPath(logDir), fileSizeLabel(logging.StderrPath(logDir)))
	if payload, err := httpGetJSON(cfg.Server.Port, "/health", 5*time.Second); err == nil {
		fmt.Fprintf(stdout, "Health: %v\n", payload["status"])
		if value, ok := payload["version"]; ok {
			fmt.Fprintf(stdout, "Version: %v\n", value)
		}
	} else {
		fmt.Fprintf(stdout, "Health: unreachable (%v)\n", err)
	}
	return 0
}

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
	if !opts.follow {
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
			currentDay = day
			newPath := filepath.Join(logDir, cfg.Logging.BaseName+"_"+day+".log")
			if reopened, err := os.Open(newPath); err == nil {
				file.Close()
				file = reopened
				offset = 0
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
	fmt.Fprintln(stdout, "config: OK")
	drift := cfg.CheckDrift(filepath.Join(root, "config", "config.example.ini"))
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
	db, err := storage.Open(ctx, cfg.Database, discardLogger())
	if err != nil {
		fmt.Fprintf(stdout, "database: FAIL (%v)\n", err)
		return 1
	}
	defer db.Close()
	if err := db.Ping(ctx); err != nil {
		fmt.Fprintf(stdout, "database: FAIL (%v)\n", err)
		return 1
	}
	schema, err := db.CheckSchema(ctx)
	if err != nil || !schema {
		fmt.Fprintln(stdout, "database schema: FAIL (run config/database_setup.sql on an empty database)")
		return 1
	}
	fmt.Fprintln(stdout, "database: OK (reachable, schema present)")

	dist := filepath.Join(root, ".local", "dist", "index.html")
	if info, err := os.Stat(dist); err == nil && info.Mode().IsRegular() {
		fmt.Fprintln(stdout, "dashboard build: OK")
	} else {
		fmt.Fprintln(stdout, "dashboard build: MISSING (cd dashboard && bun run build)")
	}

	if info, err := os.Stat(cfg.Backup.Path); err == nil {
		data, readErr := os.ReadFile(cfg.Backup.Path)
		if readErr == nil && json.Valid(data) {
			fmt.Fprintf(stdout, "backup: OK (%s, %s old)\n", humanBytes(info.Size()), time.Since(info.ModTime()).Round(time.Minute))
		} else {
			fmt.Fprintln(stdout, "backup: UNREADABLE")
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
	} else {
		listener.Close()
		fmt.Fprintf(stdout, "port %d: available\n", cfg.Server.Port)
	}
	return 0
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

func printHelp(writer io.Writer) {
	fmt.Fprint(writer, `SmartProxy - single-binary proxy pool service

Usage:
  smartproxy [serve] [--config PATH] [--debug] [--no-restore]
  smartproxy start|stop|restart|status|logs|backup|reload|doctor|version|help

Commands:
  serve     Run in the foreground (default when no command is given)
  start     Detach, write the PID file, wait for /live
  stop      SIGTERM, wait for shutdown_deadline_seconds + 2, then SIGKILL
  restart   stop, then start
  status    PID, uptime, URL, log paths and /health summary
  logs      Tail the current log file; -n N lines, -f follows the rollover
  backup    Trigger /backup-stats and print the summary
  reload    Trigger /reload-sources and print the summary
  doctor    Config, database/schema, dashboard build, backup and port checks
  version   Print the running version (with " (test)" in a worktree)
  help      This text

The database schema is created once by running config/database_setup.sql on an
empty database; the binary never changes the schema. Re-running that file drops
and recreates every table.
`)
}

func httpGetJSON(port int, path string, timeout time.Duration) (map[string]any, error) {
	client := &http.Client{Timeout: timeout}
	response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func httpPostJSON(port int, path string, connectTimeout, totalTimeout time.Duration) (map[string]any, error) {
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: connectTimeout}).DialContext}
	client := &http.Client{Transport: transport, Timeout: totalTimeout}
	response, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d%s", port, path), "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		return payload, fmt.Errorf("HTTP status %d", response.StatusCode)
	}
	return payload, nil
}

func healthCheck(port int) bool {
	payload, err := httpGetJSON(port, "/live", 2*time.Second)
	if err != nil {
		return false
	}
	return payload["status"] == "live"
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func ownedByBinary(pid int) bool {
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	executable, _ = filepath.EvalSymlinks(executable)
	if runtime.GOOS == "linux" {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if err == nil {
			target, _ = filepath.EvalSymlinks(target)
			return target == executable
		}
	}
	output, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return false
	}
	name := strings.TrimSpace(string(output))
	return filepath.Base(name) == filepath.Base(executable)
}

func processUptime(pid int) string {
	output, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "etime=").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(output))
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}
