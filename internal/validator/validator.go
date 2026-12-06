// Package validator checks proxy liveness against the configured targets.
package validator

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/proxy"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Config is one batch's validation settings, read once when the batch starts.
type Config struct {
	Targets            []string
	SuccessThreshold   int
	TargetMinSamples   int
	Timeout            time.Duration
	ConnectTimeout     time.Duration
	InsecureSkipVerify bool
	Workers            int
}

// TargetResult is one target's verdict for one proxy.
type TargetResult struct {
	Index       int
	Success     bool
	FailureKind string
	Tested      bool
}

// Result is one proxy's validation outcome.
type Result struct {
	ID            int64
	Success       bool
	LatencyMS     int
	TargetResults []TargetResult
}

// Validator runs batches.
type Validator struct {
	cfg Config
}

// New builds a validator.
func New(cfg Config) *Validator {
	return &Validator{cfg: cfg}
}

// Metadata is the batch's target-health verdict.
type Metadata struct {
	QuorumHealthy     bool
	HealthyTargets    []bool
	SuccessesByTarget []int
}

// Validate checks every proxy concurrently, bounded by Workers.
func (v *Validator) Validate(ctx context.Context, rows []domain.ValidationCandidate, onTargetFailure func(targetIndex int, kind string), onResult func(Result)) ([]Result, Metadata) {
	results := make([]Result, len(rows))
	workers := v.cfg.Workers
	if workers < 1 {
		workers = 1
	}
	if workers > len(rows) {
		workers = len(rows)
	}
	jobs := make(chan int)
	var wait sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range jobs {
				results[index] = v.validateProxy(ctx, rows[index])
				if onResult != nil {
					onResult(results[index])
				}
				for _, target := range results[index].TargetResults {
					if target.Tested && !target.Success && onTargetFailure != nil {
						onTargetFailure(target.Index, target.FailureKind)
					}
				}
			}
		}()
	}
send:
	for index := range rows {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wait.Wait()

	successesByTarget := make([]int, len(v.cfg.Targets))
	for _, result := range results {
		if result.ID == 0 {
			continue
		}
		for _, target := range result.TargetResults {
			if target.Tested && target.Success && target.Index < len(successesByTarget) {
				successesByTarget[target.Index]++
			}
		}
	}
	healthyTargets := make([]bool, len(v.cfg.Targets))
	healthyCount := 0
	for index, successes := range successesByTarget {
		healthyTargets[index] = successes >= v.cfg.TargetMinSamples
		if healthyTargets[index] {
			healthyCount++
		}
	}
	metadata := Metadata{
		QuorumHealthy:     healthyCount >= v.cfg.SuccessThreshold,
		HealthyTargets:    healthyTargets,
		SuccessesByTarget: successesByTarget,
	}
	return results, metadata
}

func (v *Validator) validateProxy(parent context.Context, row domain.ValidationCandidate) Result {
	ctx, cancel := context.WithTimeout(parent, v.cfg.Timeout)
	defer cancel()
	result := Result{ID: row.ID}
	targetResults := make([]TargetResult, len(v.cfg.Targets))
	latencies := make([]int, 0, len(v.cfg.Targets))

	type targetOutcome struct {
		index   int
		success bool
		kind    string
		latency int
	}
	outcomes := make(chan targetOutcome, len(v.cfg.Targets))
	var wait sync.WaitGroup
	successes := 0
	remaining := len(v.cfg.Targets)
	decided := false
	decidedSuccess := false
	for index, target := range v.cfg.Targets {
		wait.Add(1)
		go func(index int, target string) {
			defer wait.Done()
			started := time.Now()
			err := v.requestTarget(ctx, row, target)
			outcome := targetOutcome{index: index, success: err == nil, latency: int(time.Since(started).Milliseconds())}
			if err != nil {
				outcome.kind = failureKind(err)
			}
			select {
			case outcomes <- outcome:
			case <-ctx.Done():
			}
		}(index, target)
	}

	go func() {
		wait.Wait()
		close(outcomes)
	}()

	for outcome := range outcomes {
		if decided {
			continue
		}
		remaining--
		targetResults[outcome.index] = TargetResult{Index: outcome.index, Success: outcome.success, FailureKind: outcome.kind, Tested: true}
		if outcome.success {
			successes++
			latencies = append(latencies, outcome.latency)
		}
		if successes >= v.cfg.SuccessThreshold {
			decided = true
			decidedSuccess = true
			cancel()
		} else if successes+remaining < v.cfg.SuccessThreshold {
			decided = true
			cancel()
		}
	}

	if parent.Err() != nil {
		return Result{}
	}
	if len(latencies) > 0 {
		total := 0
		for _, latency := range latencies {
			total += latency
		}
		result.LatencyMS = total / len(latencies)
	}
	result.Success = decidedSuccess || successes >= v.cfg.SuccessThreshold
	result.TargetResults = targetResults
	return result
}

func (v *Validator) requestTarget(ctx context.Context, row domain.ValidationCandidate, target string) error {
	proxyURL := url.URL{Scheme: row.Proxy.Protocol, Host: row.Proxy.HostPort()}
	var transport *http.Transport
	switch row.Proxy.Protocol {
	case "http", "https":
		transport = &http.Transport{
			Proxy:             http.ProxyURL(&proxyURL),
			DialContext:       (&net.Dialer{Timeout: v.cfg.ConnectTimeout}).DialContext,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: v.cfg.InsecureSkipVerify},
			DisableKeepAlives: true,
			ForceAttemptHTTP2: false,
		}
	case "socks4", "socks5":
		dialer, err := v.socksDialer(ctx, row)
		if err != nil {
			return err
		}
		transport = &http.Transport{
			DialContext:       dialer,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: v.cfg.InsecureSkipVerify},
			DisableKeepAlives: true,
		}
	default:
		return fmt.Errorf("unsupported proxy protocol %q", row.Proxy.Protocol)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return &statusError{status: response.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	if err != nil {
		return err
	}
	if len(body) > 64*1024 {
		return errMalformed
	}
	if !validTargetBody(body) {
		return errMalformed
	}
	return nil
}

// validTargetBody requires a JSON object. Plain json.Valid would also accept
// null, true and arrays, which no real validation target returns.
func validTargetBody(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}

var errMalformed = errors.New("malformed response body")

type statusError struct {
	status int
}

func (e *statusError) Error() string { return fmt.Sprintf("HTTP status %d", e.status) }

func failureKind(err error) string {
	var status *statusError
	if errors.As(err, &status) {
		return "http_status"
	}
	if errors.Is(err, errMalformed) {
		return "malformed_response"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "connection"
}

func (v *Validator) socksDialer(ctx context.Context, row domain.ValidationCandidate) (func(context.Context, string, string) (net.Conn, error), error) {
	proxyAddress := row.Proxy.HostPort()
	direct := &net.Dialer{Timeout: v.cfg.ConnectTimeout}
	if row.Proxy.Protocol == "socks5" {
		base, err := proxy.SOCKS5("tcp", proxyAddress, nil, deadlineDialer{direct: direct, timeout: v.cfg.ConnectTimeout})
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, network, address string) (net.Conn, error) {
			if contextDialer, ok := base.(proxy.ContextDialer); ok {
				conn, err := contextDialer.DialContext(ctx, network, address)
				if err == nil {
					_ = conn.SetDeadline(time.Time{})
				}
				return conn, err
			}
			type dialResult struct {
				conn net.Conn
				err  error
			}
			channel := make(chan dialResult, 1)
			go func() {
				conn, err := base.Dial(network, address)
				channel <- dialResult{conn: conn, err: err}
			}()
			select {
			case result := <-channel:
				return result.conn, result.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}, nil
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialSOCKS4(ctx, direct, proxyAddress, address)
	}, nil
}

// dialSOCKS4 connects through a SOCKS4 proxy, using SOCKS4a remote hostname
// resolution when the target is not an IP literal.
func dialSOCKS4(ctx context.Context, dialer *net.Dialer, proxyAddress, targetAddress string) (net.Conn, error) {
	host, portRaw, err := net.SplitHostPort(targetAddress)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil {
		return nil, err
	}
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, err
	}
	setHandshakeDeadline(ctx, conn, dialer.Timeout)
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-stop:
		}
	}()
	defer close(stop)
	request := []byte{4, 1, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(request[2:4], uint16(port))
	ip := net.ParseIP(host)
	hostname := ""
	if ip == nil {
		copy(request[4:8], []byte{0, 0, 0, 1})
		hostname = host
	} else {
		ip4 := ip.To4()
		if ip4 == nil {
			conn.Close()
			return nil, fmt.Errorf("SOCKS4 cannot reach IPv6 target %s", host)
		}
		copy(request[4:8], ip4)
	}
	request = append(request, 0) // empty user id
	if hostname != "" {
		request = append(request, []byte(hostname)...)
		request = append(request, 0)
	}
	if _, err := conn.Write(request); err != nil {
		conn.Close()
		return nil, err
	}
	response := make([]byte, 8)
	if _, err := io.ReadFull(conn, response); err != nil {
		conn.Close()
		return nil, err
	}
	if response[1] != 90 {
		conn.Close()
		return nil, fmt.Errorf("SOCKS4 request rejected with code %d", response[1])
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

type deadlineDialer struct {
	direct  *net.Dialer
	timeout time.Duration
}

func (d deadlineDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d deadlineDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := d.direct.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	setHandshakeDeadline(ctx, conn, d.timeout)
	return conn, nil
}

func setHandshakeDeadline(ctx context.Context, conn net.Conn, timeout time.Duration) {
	deadline, ok := ctx.Deadline()
	if timeout > 0 {
		handshake := time.Now().Add(timeout)
		if !ok || handshake.Before(deadline) {
			deadline = handshake
			ok = true
		}
	}
	if ok && !deadline.IsZero() {
		_ = conn.SetDeadline(deadline)
	}
}
