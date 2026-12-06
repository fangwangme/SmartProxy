package validator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func TestEarlyDecisionDoesNotReportUntestedTargetsAsFailures(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.Contains(request.URL.Path, "slow") {
			time.Sleep(300 * time.Millisecond)
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	defer proxyServer.Close()
	parsed, err := url.Parse(proxyServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	validator := New(Config{
		Targets:          []string{"http://target.test/fast", "http://target.test/slow"},
		SuccessThreshold: 1,
		TargetMinSamples: 1,
		Timeout:          time.Second,
		ConnectTimeout:   time.Second,
		Workers:          1,
	})
	row := domain.ValidationCandidate{ID: 1, Proxy: domain.Proxy{Protocol: "http", IP: "127.0.0.1", Port: port}}
	var phantom atomic.Int32
	results, _ := validator.Validate(context.Background(), []domain.ValidationCandidate{row}, func(targetIndex int, kind string) {
		if kind == "" {
			phantom.Add(1)
		}
	}, nil)
	if phantom.Load() != 0 {
		t.Fatalf("reported %d untested targets as failures", phantom.Load())
	}
	if !results[0].Success {
		t.Fatal("the fast successful target did not decide the proxy")
	}
	if len(results[0].TargetResults) != 2 || !results[0].TargetResults[0].Tested {
		t.Fatalf("target results = %+v", results[0].TargetResults)
	}
}

func TestValidTargetBodyRequiresAJSONObject(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{body: `{"headers":{}}`, want: true},
		{body: "  {}\n", want: true},
		{body: `null`, want: false},
		{body: `true`, want: false},
		{body: `[]`, want: false},
		{body: `{bad`, want: false},
		{body: ``, want: false},
	}
	for _, tc := range cases {
		if got := validTargetBody([]byte(tc.body)); got != tc.want {
			t.Errorf("validTargetBody(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestDialSOCKS4WritesOneTerminatedRequest(t *testing.T) {
	cases := []struct {
		name     string
		target   string
		port     uint16
		wantIP   []byte
		wantHost string
	}{
		{name: "ipv4", target: "192.0.2.10:8080", port: 8080, wantIP: []byte{192, 0, 2, 10}},
		{name: "hostname", target: "proxy.example:443", port: 443, wantIP: []byte{0, 0, 0, 1}, wantHost: "proxy.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			frameErr := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					frameErr <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				head := make([]byte, 8)
				if _, err := io.ReadFull(conn, head); err != nil {
					frameErr <- err
					return
				}
				if head[0] != 4 || head[1] != 1 {
					frameErr <- fmt.Errorf("request header = %v, want version 4, connect 1", head[:2])
					return
				}
				if got := binary.BigEndian.Uint16(head[2:4]); got != tc.port {
					frameErr <- fmt.Errorf("request port = %d, want %d", got, tc.port)
					return
				}
				if !bytes.Equal(head[4:8], tc.wantIP) {
					frameErr <- fmt.Errorf("request address = %v, want %v", head[4:8], tc.wantIP)
					return
				}
				reader := bufio.NewReader(conn)
				user, err := reader.ReadString(0)
				if err != nil {
					frameErr <- fmt.Errorf("read user id: %w", err)
					return
				}
				if user != "\x00" {
					frameErr <- fmt.Errorf("user id = %q, want an empty NUL-terminated field", user)
					return
				}
				if tc.wantHost != "" {
					host, err := reader.ReadString(0)
					if err != nil {
						frameErr <- fmt.Errorf("read hostname: %w", err)
						return
					}
					if got := strings.TrimSuffix(host, "\x00"); got != tc.wantHost {
						frameErr <- fmt.Errorf("hostname = %q, want %q", got, tc.wantHost)
						return
					}
				}
				// The client is waiting for the reply, so anything already
				// buffered after the request is an extra byte.
				_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				extra, err := reader.ReadByte()
				if err == nil {
					frameErr <- fmt.Errorf("request has an extra trailing byte %#x", extra)
					return
				}
				_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
				if _, err := conn.Write([]byte{0, 90, 0, 0, 0, 0, 0, 0}); err != nil {
					frameErr <- err
					return
				}
				frameErr <- nil
			}()

			conn, err := dialSOCKS4(context.Background(), &net.Dialer{Timeout: time.Second}, listener.Addr().String(), tc.target)
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			if err := <-frameErr; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHandshakeDeadlineUsesTheShorterConnectTimeout(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	setHandshakeDeadline(ctx, client, 50*time.Millisecond)
	started := time.Now()
	var buffer [1]byte
	if _, err := client.Read(buffer[:]); err == nil {
		t.Fatal("read on an idle pipe succeeded")
	}
	if elapsed := time.Since(started); elapsed > 400*time.Millisecond {
		t.Fatalf("handshake waited %s, want about the 50ms connect timeout", elapsed)
	}
}
