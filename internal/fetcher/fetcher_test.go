package fetcher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseLinesAcceptsValidRowsAndDropsMalformedOnes(t *testing.T) {
	body := strings.Join([]string{
		"http://192.0.2.1:8080",
		"socks5://[2001:db8::1]:1080",
		"198.51.100.2:3128",
		"http://[2001:db8::2]:8080",
		"not-a-proxy",
		"http://user:pass@192.0.2.3:80",
		"http://192.0.2.4:99999",
		"http://192.0.2.5:80\x00",
	}, "\n")
	proxies, rejected := ParseLines(body, "http")
	if len(proxies) != 4 {
		t.Fatalf("proxies = %d, want 4: %+v", len(proxies), proxies)
	}
	if rejected != 4 {
		t.Fatalf("rejected = %d, want 4", rejected)
	}
	if proxies[0].URL() != "http://192.0.2.1:8080" {
		t.Fatalf("first proxy = %s", proxies[0].URL())
	}
	if proxies[1].URL() != "socks5://[2001:db8::1]:1080" {
		t.Fatalf("IPv6 proxy = %s", proxies[1].URL())
	}
}

func TestFetchRetriesTransientFailuresButNotNotFound(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if attempts.Add(1) == 1 {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = writer.Write([]byte("http://192.0.2.1:8080\n"))
	}))
	defer server.Close()
	fetcher := New(Config{ConnectTimeout: time.Second, TotalTimeout: time.Second, Retries: 1, RetryDelay: time.Millisecond, MaxResponseBytes: 1024})
	body, err := fetcher.Fetch(context.Background(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "http://192.0.2.1:8080\n" {
		t.Fatalf("body = %q", body)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}

	attempts.Store(0)
	notFound := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		attempts.Add(1)
		writer.WriteHeader(http.StatusNotFound)
	}))
	defer notFound.Close()
	if _, err := fetcher.Fetch(context.Background(), notFound.URL); err == nil {
		t.Fatal("expected a 404 to fail")
	}
	if attempts.Load() != 1 {
		t.Fatalf("404 attempts = %d, want 1", attempts.Load())
	}
}

func TestFetchRejectsOversizedBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("0123456789"))
	}))
	defer server.Close()
	fetcher := New(Config{ConnectTimeout: time.Second, TotalTimeout: time.Second, MaxResponseBytes: 9})
	if _, err := fetcher.Fetch(context.Background(), server.URL); err == nil {
		t.Fatal("expected an oversized body to fail")
	}
}

func TestBackoffUsesTheFailureClassCap(t *testing.T) {
	cfg := Config{BackoffBase: 30 * time.Second, BackoffMax: time.Hour, BackoffTransientMax: 5 * time.Minute}
	if got := Backoff(cfg, 10, true); got != 5*time.Minute {
		t.Fatalf("transient backoff = %v, want 5m", got)
	}
	if got := Backoff(cfg, 10, false); got != time.Hour {
		t.Fatalf("persistent backoff = %v, want 1h", got)
	}
}
