// Package logging writes the daily service log and, in a foreground terminal,
// a copy to stderr.
package logging

import (
	"compress/gzip"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultRetentionDays is the number of daily files kept when the config
	// leaves log_retention_days unset. It includes the current day.
	DefaultRetentionDays = 3
	// StderrMaxBytes is the size at which the crash-output file rotates to a
	// single .1 backup. Crash output is not part of the daily rotation because
	// it can arrive without going through the logger.
	StderrMaxBytes int64 = 10 << 20
)

// Sink is the rotating daily log file.
type Sink struct {
	mu            sync.Mutex
	dir           string
	base          string
	retentionDays int
	day           string
	file          *os.File
	closed        bool

	maintenance chan struct{}
	done        chan struct{}
	worker      sync.WaitGroup
}

// New opens the daily log and returns a logger. The caller closes the sink.
func New(dir, base string, retentionDays int, debug bool, stderrTTY bool) (*slog.Logger, *Sink, error) {
	return newAt(dir, base, retentionDays, debug, stderrTTY, time.Now())
}

func newAt(dir, base string, retentionDays int, debug bool, stderrTTY bool, now time.Time) (*slog.Logger, *Sink, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, err
	}
	if retentionDays < 1 {
		retentionDays = DefaultRetentionDays
	}
	sink := &Sink{dir: dir, base: base, retentionDays: retentionDays,
		maintenance: make(chan struct{}, 1), done: make(chan struct{})}
	if err := sink.open(now); err != nil {
		return nil, nil, err
	}
	// A service restarted every day never reaches the midnight rollover, so
	// compress the files it missed before deleting anything outside retention.
	sink.removeOld(now)
	sink.compressPast(now)
	sink.worker.Add(1)
	go sink.maintain()
	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	writers := []io.Writer{sink}
	if stderrTTY {
		writers = append(writers, os.Stderr)
	}
	writer := io.MultiWriter(writers...)
	handler := slog.NewTextHandler(writer, &slog.HandlerOptions{Level: level})
	return slog.New(handler), sink, nil
}

// StderrPath is the crash-output file. When started in the background it
// rotates to .1 at StderrMaxBytes; one previous file is kept.
func StderrPath(dir string) string {
	return filepath.Join(dir, "smartproxy.stderr.log")
}

// PrepareStderr rotates the crash-output file when it has reached maxBytes.
// It is called before the background child opens the file for append.
func PrepareStderr(path string, maxBytes int64) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	if maxBytes <= 0 || info.Size() < maxBytes {
		return nil
	}
	backup := path + ".1"
	if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Rename(path, backup)
}

func (s *Sink) open(now time.Time) error {
	day := now.Format("2006-01-02")
	name := fmt.Sprintf("%s_%s.log", s.base, day)
	file, err := os.OpenFile(filepath.Join(s.dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if s.file != nil {
		_ = s.file.Close()
	}
	s.file = file
	s.day = day
	return nil
}

func (s *Sink) Write(data []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	now := time.Now()
	rolled := false
	if s.file == nil || now.Format("2006-01-02") != s.day {
		if err := s.open(now); err != nil {
			return 0, err
		}
		rolled = true
	}
	written, err := s.file.Write(data)
	if rolled {
		// Compressing yesterday's file can take seconds; never hold the log
		// mutex (and every other writer) for it. The worker runs one job at a
		// time and Close waits for it.
		select {
		case s.maintenance <- struct{}{}:
		default:
		}
	}
	return written, err
}

func (s *Sink) maintain() {
	defer s.worker.Done()
	for {
		select {
		case <-s.maintenance:
			now := time.Now()
			s.removeOld(now)
			s.compressPast(now)
		case <-s.done:
			return
		}
	}
}

// Close flushes the current file and waits for any queued maintenance.
func (s *Sink) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		s.worker.Wait()
		return nil
	}
	s.closed = true
	if s.file == nil {
		close(s.done)
		s.mu.Unlock()
		s.worker.Wait()
		return nil
	}
	err := s.file.Sync()
	closeErr := s.file.Close()
	s.file = nil
	close(s.done)
	s.mu.Unlock()
	s.worker.Wait()
	if err != nil {
		return err
	}
	return closeErr
}

func (s *Sink) compressPast(now time.Time) {
	today := now.Format("2006-01-02")
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	prefix := s.base + "_"
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".log") {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".log")
		if day == today {
			continue
		}
		if _, err := time.Parse("2006-01-02", day); err != nil {
			continue
		}
		s.compress(day)
	}
}

func (s *Sink) compress(day string) {
	source := filepath.Join(s.dir, fmt.Sprintf("%s_%s.log", s.base, day))
	target := source + ".gz"
	input, err := os.Open(source)
	if err != nil {
		return
	}
	defer input.Close()
	output, err := os.Create(target)
	if err != nil {
		return
	}
	writer := gzip.NewWriter(output)
	if _, err := io.Copy(writer, input); err != nil {
		writer.Close()
		output.Close()
		os.Remove(target)
		return
	}
	if err := writer.Close(); err != nil {
		output.Close()
		os.Remove(target)
		return
	}
	if err := output.Close(); err != nil {
		os.Remove(target)
		return
	}
	_ = os.Remove(source)
}

func (s *Sink) removeOld(now time.Time) {
	cutoff := now.AddDate(0, 0, 1-s.retentionDays).Format("2006-01-02")
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	prefix := s.base + "_"
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(name, prefix)
		day := strings.TrimSuffix(strings.TrimSuffix(rest, ".gz"), ".log")
		if len(day) == 10 && day < cutoff {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		_ = os.Remove(filepath.Join(s.dir, name))
	}
}
