package logging

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readGzip(t *testing.T, path string) string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestStartupCompressesPreviousLogsAndDeletesExpiredOnes(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.Local)
	writeFile(t, dir, "proxy_2026-12-05.log", "yesterday")
	writeFile(t, dir, "proxy_2026-12-04.log", "two days ago")
	writeFile(t, dir, "proxy_2026-11-01.log", "expired")

	_, sink, err := newAt(dir, "proxy", 3, false, false, now)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	for _, day := range []string{"2026-12-05", "2026-12-04"} {
		logPath := filepath.Join(dir, "proxy_"+day+".log")
		if _, err := os.Stat(logPath); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", logPath, err)
		}
		if got := readGzip(t, logPath+".gz"); got == "" {
			t.Fatalf("%s.gz is empty", logPath)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "proxy_2026-11-01.log")); !os.IsNotExist(err) {
		t.Fatalf("expired log still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "proxy_2026-12-06.log")); err != nil {
		t.Fatalf("current log missing: %v", err)
	}
}

func TestRetentionOneKeepsOnlyToday(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.Local)
	writeFile(t, dir, "proxy_2026-12-05.log", "yesterday")

	_, sink, err := newAt(dir, "proxy", 1, false, false, now)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()

	if _, err := os.Stat(filepath.Join(dir, "proxy_2026-12-05.log")); !os.IsNotExist(err) {
		t.Fatalf("yesterday still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "proxy_2026-12-05.log.gz")); !os.IsNotExist(err) {
		t.Fatalf("yesterday was compressed instead of deleted: %v", err)
	}
}

func TestPrepareStderrRotatesAtTheLimitAndKeepsOneBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "smartproxy.stderr.log")
	writeFile(t, filepath.Dir(path), filepath.Base(path), "first crash output")
	if err := PrepareStderr(path, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("current stderr file still exists: %v", err)
	}
	body, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "first crash output" {
		t.Fatalf("backup = %q", body)
	}

	writeFile(t, filepath.Dir(path), filepath.Base(path), "small")
	if err := PrepareStderr(path, 10); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "small" {
		t.Fatalf("small file was rotated: %q, %v", body, err)
	}

	writeFile(t, filepath.Dir(path), filepath.Base(path), "second crash output")
	if err := PrepareStderr(path, 10); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "second crash output" {
		t.Fatalf("backup was not replaced: %q", body)
	}
}
