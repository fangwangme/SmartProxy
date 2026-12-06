package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/logging"
)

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
	if err := logging.PrepareStderr(stderrPath, logging.StderrMaxBytes); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer stderrFile.Close()
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer readyRead.Close()
	childArgs := []string{"serve", "--config", opts.config, "--ready-fd", "3"}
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
	command.ExtraFiles = []*os.File{readyWrite}
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		readyWrite.Close()
		fmt.Fprintln(stderr, err)
		return 1
	}
	readyWrite.Close()
	pid := command.Process.Pid
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o644); err != nil {
		fmt.Fprintln(stderr, err)
		terminateChild(pid)
		_ = os.Remove(pidPath)
		return 1
	}
	url := fmt.Sprintf("http://localhost:%d", cfg.Server.Port)
	// The child writes one byte after its listener is bound. Reading that pipe
	// proves this PID owns the port; polling /live could be answered by an
	// incumbent instance while the new child is still shutting down.
	ready := make(chan bool, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := readyRead.Read(buffer)
		ready <- err == nil && buffer[0] == 1
	}()
	live := false
	childExited := false
	deadline := time.Now().Add(30 * time.Second)
loop:
	for time.Now().Before(deadline) {
		if !processAlive(pid) || !ownedByBinary(pid) {
			break
		}
		select {
		case live = <-ready:
			if !live {
				// The child exited before binding its listener (bad config,
				// occupied port, schema mismatch). Reap it and fail now
				// instead of spinning on the zombie's PID for 30 seconds.
				childExited = true
				break loop
			}
		case <-time.After(200 * time.Millisecond):
		}
		if live {
			break
		}
	}
	if !live {
		if childExited {
			_ = command.Wait()
		}
		fmt.Fprintf(stderr, "Failed to start SmartProxy. Check log: %s\n", stderrPath)
		// The child may have exited and its PID been reused before the health
		// check gave up; only signal a process that is still this binary.
		if !childExited && processAlive(pid) && ownedByBinary(pid) {
			terminateChild(pid)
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
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	if pid <= 0 || !processAlive(pid) {
		fmt.Fprintln(stdout, "SmartProxy is not running.")
		_ = os.Remove(pidPath)
		return 0
	}
	if !ownedByBinary(pid) {
		fmt.Fprintln(stdout, "PID file refers to another process; not treating it as SmartProxy.")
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

func terminateChild(pid int) {
	if !processAlive(pid) {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 20 && processAlive(pid); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if processAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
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
			target = strings.TrimSuffix(target, " (deleted)")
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
