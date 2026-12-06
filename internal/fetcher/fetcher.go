// Package fetcher downloads proxy lists and parses their rows.
package fetcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Config is the [fetcher] section.
type Config struct {
	ConnectTimeout      time.Duration
	TotalTimeout        time.Duration
	Retries             int
	RetryDelay          time.Duration
	BackoffBase         time.Duration
	BackoffMax          time.Duration
	BackoffTransientMax time.Duration
	MaxResponseBytes    int64
}

// Error is a fetch failure tagged with how long it is worth waiting.
type Error struct {
	Message   string
	Transient bool
}

func (e *Error) Error() string { return e.Message }

// Fetcher downloads one list at a time.
type Fetcher struct {
	cfg    Config
	client *http.Client
}

// New builds a fetcher that honours the environment's proxy settings, as the
// curl it replaces did.
func New(cfg Config) *Fetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	transport.DialContext = (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
	return &Fetcher{
		cfg: cfg,
		client: &http.Client{
			Transport: transport,
			Timeout:   cfg.TotalTimeout,
		},
	}
}

var transientStatuses = map[int]bool{408: true, 425: true, 429: true, 500: true, 502: true, 503: true, 504: true}

// Fetch downloads the URL, following redirects and retrying transient
// failures. A body larger than max_response_bytes is a failure, never a
// truncated success.
func (f *Fetcher) Fetch(ctx context.Context, url string) ([]byte, error) {
	attempts := f.cfg.Retries + 1
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, &Error{Message: ctx.Err().Error(), Transient: true}
			case <-time.After(f.cfg.RetryDelay):
			}
		}
		body, err := f.fetchOnce(ctx, url)
		if err == nil {
			return body, nil
		}
		lastErr = err
		var fetchErr *Error
		if !asFetchError(err, &fetchErr) || !fetchErr.Transient {
			return nil, err
		}
	}
	return nil, lastErr
}

func (f *Fetcher) fetchOnce(ctx context.Context, url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, &Error{Message: "build request: " + err.Error(), Transient: false}
	}
	response, err := f.client.Do(request)
	if err != nil {
		return nil, &Error{Message: err.Error(), Transient: true}
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return nil, &Error{
			Message:   fmt.Sprintf("HTTP status %d", response.StatusCode),
			Transient: transientStatuses[response.StatusCode],
		}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, f.cfg.MaxResponseBytes+1))
	if err != nil {
		return nil, &Error{Message: err.Error(), Transient: true}
	}
	if int64(len(body)) > f.cfg.MaxResponseBytes {
		return nil, &Error{
			Message:   fmt.Sprintf("response exceeds max_response_bytes (%d)", f.cfg.MaxResponseBytes),
			Transient: false,
		}
	}
	return body, nil
}

func asFetchError(err error, target **Error) bool {
	return errors.As(err, target)
}

// ParseLines turns a list body into validated proxy rows.
func ParseLines(text, defaultProtocol string) ([]domain.Proxy, int) {
	seen := map[domain.Proxy]struct{}{}
	var proxies []domain.Proxy
	rejected := 0
	for _, line := range splitLines(text) {
		if line == "" {
			continue
		}
		proxy, ok := domain.ParseProxyLine(line, defaultProtocol)
		if !ok {
			rejected++
			continue
		}
		if _, duplicate := seen[proxy]; duplicate {
			continue
		}
		seen[proxy] = struct{}{}
		proxies = append(proxies, proxy)
	}
	return proxies, rejected
}

func splitLines(text string) []string {
	var lines []string
	start := 0
	for index := 0; index < len(text); index++ {
		if text[index] != '\n' {
			continue
		}
		lines = append(lines, trimLine(text[start:index]))
		start = index + 1
	}
	if start < len(text) {
		lines = append(lines, trimLine(text[start:]))
	}
	return lines
}

func trimLine(value string) string {
	for len(value) > 0 && (value[len(value)-1] == '\r' || value[len(value)-1] == ' ' || value[len(value)-1] == '\t') {
		value = value[:len(value)-1]
	}
	for len(value) > 0 && (value[0] == ' ' || value[0] == '\t') {
		value = value[1:]
	}
	return value
}

// Backoff is the exponential source backoff, capped by failure class.
func Backoff(cfg Config, failures int, transient bool) time.Duration {
	cap := cfg.BackoffMax
	if transient {
		cap = cfg.BackoffTransientMax
	}
	exponent := failures - 1
	if exponent < 0 {
		exponent = 0
	}
	if exponent > 16 {
		exponent = 16
	}
	growth := time.Duration(float64(cfg.BackoffBase) * float64(int64(1)<<exponent))
	if growth > cap {
		return cap
	}
	return growth
}

// IsTransient reports whether an error waits the short cap.
func IsTransient(err error) bool {
	var fetchErr *Error
	if asFetchError(err, &fetchErr) {
		return fetchErr.Transient
	}
	return true
}
