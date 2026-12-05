package validator

import (
	"context"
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
