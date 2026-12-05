package api

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/manager"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scoring"
	"github.com/fangwangme/SmartProxy/internal/state"
	"github.com/fangwangme/SmartProxy/internal/storage"
)

type fakeRuntime struct {
	cfg   *config.Config
	store *state.Store
}

func (f *fakeRuntime) Config() *config.Config               { return f.cfg }
func (f *fakeRuntime) Version() string                      { return "3.3.9 (test)" }
func (f *fakeRuntime) Store() *state.Store                  { return f.store }
func (f *fakeRuntime) DB() *storage.DB                      { return nil }
func (f *fakeRuntime) DashboardSources() []string           { return []string{"default"} }
func (f *fakeRuntime) Handout(source string) *state.Handout { return f.store.Handout(source) }
func (f *fakeRuntime) PremiumHandout() *state.Handout       { return f.store.PremiumHandout() }
func (f *fakeRuntime) PendingJobs() map[string]bool         { return map[string]bool{} }
func (f *fakeRuntime) Backup(context.Context) map[string]any {
	return map[string]any{"status": "success"}
}
func (f *fakeRuntime) Reload(context.Context) (map[string]any, error) {
	return map[string]any{"status": "success"}, nil
}
func (f *fakeRuntime) Ready(context.Context) manager.Readiness {
	return manager.Readiness{Ready: true, Status: "ready"}
}

func testServer(t *testing.T) (*Server, *state.Store) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	params := state.Params{
		Scoring: scoring.Params{Prior: 0.05, SlowAlpha: 0.12, FastAlpha: 0.3, HalfLife: 24 * time.Hour, RecentLimit: 100},
		Shape: routing.Shape{
			CandidatePoolSize: 300, ExplorationSlots: 30, SoftmaxTemperature: 14,
			SelectionStrategy: "uniform", SelectionWeightFloor: 1, TopTierLoadPercentage: 50,
		},
		Baseline: 5, PremiumMinUsage: 0, PremiumPoolSize: 20, TopTierSize: 100, MaxPoolSize: 200,
		StatsMultiplier: 20, InflightTimeout: 120 * time.Second, DedupTTL: 300 * time.Second, DedupCap: 100000,
		PredefinedSources: []string{"default"}, DefaultSource: "default",
		Outage: state.OutageParams{Enabled: true, WindowSize: 20, WindowMaxSize: 200, MinDistinct: 10, FalsePositive: 0.001, BaselineAlpha: 0.2, HealthyRatio: 0.5, FailureRatio: 0.1, RecoveryRatio: 0.3},
	}
	store := state.New(params, logger)
	clock := 1_000_000.0
	store.SetClock(func() float64 { return clock })
	cfg := &config.Config{}
	cfg.TestVersion = true
	cfg.Server.AllowedIPs = nil
	cfg.Server.CORSAllowedOrigins = []string{"https://dash.example"}
	cfg.SourcePool.MaxFeedbackLatencyMS = 86400000
	cfg.Sources.Predefined = []string{"default"}
	cfg.Sources.DefaultSource = "default"
	return New(&fakeRuntime{cfg: cfg, store: store}, t.TempDir(), logger), store
}

func request(server *Server, method, target, remote, body string, headers map[string]string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	req.RemoteAddr = remote
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	return recorder
}

func TestInternalRoutesRequireLoopbackWithoutForwardingHeaders(t *testing.T) {
	server, _ := testServer(t)
	if got := request(server, http.MethodGet, "/metrics", "127.0.0.1:1234", "", nil).Code; got != http.StatusOK {
		t.Fatalf("loopback /metrics = %d, want 200", got)
	}
	if got := request(server, http.MethodGet, "/metrics", "127.0.0.1:1234", "", map[string]string{"X-Forwarded-For": "203.0.113.5"}).Code; got != http.StatusForbidden {
		t.Fatalf("forwarded /metrics = %d, want 403", got)
	}
	if got := request(server, http.MethodGet, "/health", "203.0.113.9:1234", "", nil).Code; got != http.StatusForbidden {
		t.Fatalf("external /health = %d, want 403", got)
	}
}

func TestBrowserRequestsAreRefusedOnInternalAndFeedback(t *testing.T) {
	server, store := testServer(t)
	if got := request(server, http.MethodPost, "/backup-stats", "127.0.0.1:1", "", map[string]string{"Origin": "https://evil.example"}).Code; got != http.StatusForbidden {
		t.Fatalf("/backup-stats with Origin = %d, want 403", got)
	}
	body := `{"source":"default","proxy":"http://192.0.2.1:1","status":100}`
	if got := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", body, map[string]string{
		"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site",
	}).Code; got != http.StatusForbidden {
		t.Fatalf("/feedback cross-site = %d, want 403", got)
	}
	if counters := store.Counters(); counters.AcceptedSuccess != 0 || counters.Unmatched != 0 {
		t.Fatalf("refused feedback changed state: %+v", counters)
	}
}

func TestCORSOnlyOnAPIAndOnlyForConfiguredOrigins(t *testing.T) {
	server, _ := testServer(t)
	allowed := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"Origin": "https://dash.example"})
	if got := allowed.Header().Get("Access-Control-Allow-Origin"); got != "https://dash.example" {
		t.Fatalf("api allowed origin header = %q", got)
	}
	denied := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"Origin": "https://evil.example"})
	if got := denied.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("api denied origin header = %q, want empty", got)
	}
	external := request(server, http.MethodGet, "/get-proxy?source=default", "127.0.0.1:1", "", map[string]string{"Origin": "https://dash.example"})
	if got := external.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("non-api route got CORS header %q", got)
	}
	internal := request(server, http.MethodGet, "/metrics", "127.0.0.1:1", "", map[string]string{"Origin": "https://dash.example"})
	if got := internal.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("/metrics got CORS header %q", got)
	}
	if internal.Header().Get("X-Server-Time") == "" {
		t.Fatal("/metrics is missing X-Server-Time")
	}
}

func TestExternalAccessUsesAllowedIPsAndTrustedProxyChain(t *testing.T) {
	server, _ := testServer(t)
	if got := request(server, http.MethodGet, "/api/sources", "203.0.113.9:1", "", nil).Code; got != http.StatusForbidden {
		t.Fatalf("unlisted external client = %d, want 403", got)
	}
	server.manager.(*fakeRuntime).cfg.Server.AllowedIPs = []net.IP{net.ParseIP("203.0.113.9")}
	if got := request(server, http.MethodGet, "/api/sources", "203.0.113.9:1", "", nil).Code; got != http.StatusOK {
		t.Fatalf("allowed external client = %d, want 200", got)
	}
	server.manager.(*fakeRuntime).cfg.Server.TrustProxyHeaders = true
	server.manager.(*fakeRuntime).cfg.Server.TrustedProxyIPs = []net.IP{net.ParseIP("127.0.0.1")}
	if got := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"X-Forwarded-For": "203.0.113.9, 127.0.0.1"}).Code; got != http.StatusOK {
		t.Fatalf("trusted chain = %d, want 200", got)
	}
	if got := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"X-Forwarded-For": "198.51.100.4, garbage"}).Code; got != http.StatusForbidden {
		t.Fatalf("malformed chain = %d, want 403", got)
	}
}

func TestFeedbackWireContract(t *testing.T) {
	server, store := testServer(t)
	proxy := "http://192.0.2.20:8080"
	store.ApplySync(map[string]struct{}{proxy: {}}, nil, 1_000_000)
	handout := store.Handout("default")
	if handout == nil {
		t.Fatal("expected a handout")
	}
	good := `{"source":"default","proxy":"` + proxy + `","status":100,"handout_id":"` + handout.HandoutID + `"}`
	if got := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", good, map[string]string{"Content-Type": "application/json"}).Code; got != http.StatusOK {
		t.Fatalf("first report = %d, want 200", got)
	}
	duplicate := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", good, map[string]string{"Content-Type": "application/json"})
	if duplicate.Code != http.StatusOK || !strings.Contains(duplicate.Body.String(), `"duplicate":true`) {
		t.Fatalf("repeat report = %d %s", duplicate.Code, duplicate.Body.String())
	}
	second := store.Handout("default")
	mismatch := `{"source":"default","proxy":"http://192.0.2.21:8080","status":100,"handout_id":"` + second.HandoutID + `"}`
	if got := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", mismatch, map[string]string{"Content-Type": "application/json"}).Code; got != http.StatusBadRequest {
		t.Fatalf("mismatch = %d, want 400", got)
	}
	unknown := `{"source":"default","proxy":"http://192.0.2.22:1","status":100,"handout_id":"unknown"}`
	if got := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", unknown, map[string]string{"Content-Type": "application/json"}).Code; got != http.StatusOK {
		t.Fatalf("unknown handout id = %d, want 200", got)
	}
	unscored := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", `{"source":"default","proxy":"`+proxy+`","status":0}`, map[string]string{"Content-Type": "application/json"})
	if unscored.Code != http.StatusOK || !strings.Contains(unscored.Body.String(), `"scored":false`) {
		t.Fatalf("unscored status = %d %s", unscored.Code, unscored.Body.String())
	}
}

func TestFeedbackRejectsMalformedPayloads(t *testing.T) {
	server, _ := testServer(t)
	cases := []string{
		`{"source":1,"proxy":"p","status":100}`,
		`{"source":"default","proxy":"","status":100}`,
		`{"source":"default","proxy":"p","status":true}`,
		`{"source":"default","proxy":"p","status":"100"}`,
		`{"source":"default","proxy":"p","status":100,"response_time_ms":-1}`,
		`{"source":"default","proxy":"p","status":100,"response_time_ms":1.5e999}`,
		`{"source":"default","proxy":"p","status":100,"failure_kind":7}`,
		`{"source":"default","proxy":"p","status":100,"handout_id":7}`,
	}
	for _, body := range cases {
		response := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", body, map[string]string{"Content-Type": "application/json"})
		if response.Code != http.StatusBadRequest {
			t.Errorf("body %s = %d, want 400", body, response.Code)
		}
	}
	wrongType := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", `{"source":"default","proxy":"p","status":100}`, map[string]string{"Content-Type": "text/plain"})
	if wrongType.Code != http.StatusBadRequest {
		t.Fatalf("text/plain body = %d, want 400", wrongType.Code)
	}
	longSource := `{"source":"` + strings.Repeat("a", 51) + `","proxy":"p","status":100}`
	if got := request(server, http.MethodPost, "/feedback", "127.0.0.1:1", longSource, map[string]string{"Content-Type": "application/json"}).Code; got != http.StatusBadRequest {
		t.Fatalf("51-character source = %d, want 400", got)
	}
}
