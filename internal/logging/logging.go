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

// Sink is the rotating daily log file.
type Sink struct {
	mu   sync.Mutex
	dir  string
	base string
	day  string
	file *os.File
}

// New opens the daily log and returns a logger. The caller closes the sink.
func New(dir, base string, debug bool, stderrTTY bool) (*slog.Logger, *Sink, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, nil, err
	}
	sink := &Sink{dir: dir, base: base}
	if err := sink.open(time.Now()); err != nil {
		return nil, nil, err
	}
	sink.removeOld(time.Now())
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

// StderrPath is the crash-output file the launcher never rotates.
func StderrPath(dir string) string {
	return filepath.Join(dir, "smartproxy.stderr.log")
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
	now := time.Now()
	if s.file == nil || now.Format("2006-01-02") != s.day {
		previous := s.day
		if err := s.open(now); err != nil {
			return 0, err
		}
		if previous != "" {
			s.compress(previous)
			s.removeOld(now)
		}
	}
	return s.file.Write(data)
}

// Close flushes the current file.
func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Sync()
	closeErr := s.file.Close()
	s.file = nil
	if err != nil {
		return err
	}
	return closeErr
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
	cutoff := now.AddDate(0, 0, -2).Format("2006-01-02")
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
