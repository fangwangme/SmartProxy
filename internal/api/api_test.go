package api

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scoring"
	"github.com/fangwangme/SmartProxy/internal/state"
)

type fakeRuntime struct {
	settings Settings
	store    *state.Store

	dailySuccess int64
	dailyFailure int64
	dailyFound   bool
	statsRows    []domain.MinuteStat
	statsErr     error
	statsCalls   atomic.Int32
}

func (f *fakeRuntime) Settings() Settings                    { return f.settings }
func (f *fakeRuntime) Version() string                       { return "3.4.1 (test)" }
func (f *fakeRuntime) DashboardSources() []string            { return []string{"default"} }
func (f *fakeRuntime) PendingJobs() map[string]bool          { return map[string]bool{} }
func (f *fakeRuntime) Handout(source string) *domain.Handout { return f.store.Handout(source) }
func (f *fakeRuntime) PremiumHandout() *domain.Handout       { return f.store.PremiumHandout() }
func (f *fakeRuntime) Backup(context.Context) map[string]any {
	return map[string]any{"status": "success"}
}
func (f *fakeRuntime) Reload(context.Context) (map[string]any, error) {
	return map[string]any{"status": "success"}, nil
}
func (f *fakeRuntime) Ready(context.Context) domain.Readiness {
	return domain.Readiness{Ready: true, Status: "ready"}
}
func (f *fakeRuntime) Status() domain.StatusView {
	counters := f.store.Counters()
	_, active, reserve, premium := f.store.PoolCounts()
	return domain.StatusView{
		ActiveProxies: active, ReserveProxies: reserve, PremiumProxies: premium,
		Guards: f.store.GuardStates(), UnmatchedTotal: counters.Unmatched,
	}
}
func (f *fakeRuntime) Counters() domain.FeedbackCounters {
	counters := f.store.Counters()
	return domain.FeedbackCounters{
		AcceptedSuccess: counters.AcceptedSuccess, AcceptedFailure: counters.AcceptedFailure,
		AcceptedUnscored: counters.AcceptedUnscored, Unmatched: counters.Unmatched,
		Duplicate: counters.Duplicate, Mismatch: counters.Mismatch, DedupEvictions: counters.DedupEvictions,
	}
}
func (f *fakeRuntime) BufferStats(now float64) (int, float64) { return f.store.BufferStats(now) }
func (f *fakeRuntime) BufferDropped() (int64, int64, int64) {
	return f.store.BufferDropped()
}
func (f *fakeRuntime) ValidationFailureCounts() map[[2]string]int64 {
	return map[[2]string]int64{}
}
func (f *fakeRuntime) Durations() (float64, float64, float64) { return 0, 0, 0 }
func (f *fakeRuntime) ProcessFeedback(source, proxy string, status int, latency *float64, failureKind, handoutID string) domain.FeedbackResult {
	return f.store.ProcessFeedback(source, proxy, status, latency, failureKind, handoutID)
}
func (f *fakeRuntime) DailyStats(context.Context, string, time.Time, time.Time) (int64, int64, bool, error) {
	return f.dailySuccess, f.dailyFailure, f.dailyFound, f.statsErr
}
func (f *fakeRuntime) TimeseriesStats(context.Context, string, time.Time, time.Time) ([]domain.MinuteStat, error) {
	f.statsCalls.Add(1)
	return f.statsRows, f.statsErr
}
func (f *fakeRuntime) OverviewStats(context.Context, time.Time, time.Time) ([]domain.MinuteStat, error) {
	f.statsCalls.Add(1)
	return f.statsRows, f.statsErr
}

func testBuilder(view state.View) domain.Snapshot {
	pools := make(map[string]domain.CandidateDraw, len(view.Params.PredefinedSources))
	for _, source := range view.Params.PredefinedSources {
		stats := view.Stats[source]
		var topTier map[string]struct{}
		if view.Params.Shape.SelectionStrategy == "tiered" {
			topTier = routing.TopTier(stats, view.Active, view.Params.Baseline, view.Params.MaxPoolSize, view.Params.TopTierSize, view.Params.Shape.AllowsSocks(source))
		}
		pools[source] = routing.BuildPool(source, stats, view.Active, view.Reserve, topTier,
			view.Params.Baseline, view.Params.Shape)
	}
	active := make(map[string]struct{}, len(view.Active))
	for proxy := range view.Active {
		active[proxy] = struct{}{}
	}
	return domain.Snapshot{
		Pools:   pools,
		Premium: routing.BuildPremiumList(view.Stats, view.Active, view.Params.PremiumMinUsage, view.Params.Baseline, view.Params.PremiumPoolSize, view.Params.Shape),
		Active:  active,
		Reserve: append([]string(nil), view.Reserve...),
	}
}

func testServer(t *testing.T) (*Server, *state.Store) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	params := state.Params{
		Scoring: scoring.Params{Prior: 0.05, SlowAlpha: 0.12, FastAlpha: 0.3, HalfLife: 24 * time.Hour, RecentLimit: 100},
		Shape: domain.Shape{
			CandidatePoolSize: 300, ExplorationSlots: 30, SoftmaxTemperature: 14,
			SelectionStrategy: "uniform", SelectionWeightFloor: 1, TopTierLoadPercentage: 50,
		},
		Baseline: 5, PremiumMinUsage: 0, PremiumPoolSize: 20, TopTierSize: 100, MaxPoolSize: 200,
		StatsMultiplier: 20, InflightTimeout: 120 * time.Second, DedupTTL: 300 * time.Second, DedupCap: 100000,
		PredefinedSources: []string{"default"}, DefaultSource: "default",
		Outage: state.OutageParams{Enabled: true, WindowSize: 20, WindowMaxSize: 200, MinDistinct: 10, FalsePositive: 0.001, BaselineAlpha: 0.2, HealthyRatio: 0.5, FailureRatio: 0.1, RecoveryRatio: 0.3},
	}
	store := state.New(params, logger, testBuilder, routing.Draw)
	clock := 1_000_000.0
	store.SetClock(func() float64 { return clock })
	settings := Settings{
		Sources:              []string{"default"},
		CORSAllowedOrigins:   []string{"https://dash.example"},
		MaxFeedbackLatencyMS: 86400000,
	}
	return New(&fakeRuntime{settings: settings, store: store}, t.TempDir(), logger), store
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

func TestAPIPreflightStillChecksTheIPAllowlist(t *testing.T) {
	server, _ := testServer(t)
	denied := request(server, http.MethodOptions, "/api/sources", "203.0.113.9:1", "", map[string]string{
		"Origin": "https://dash.example", "Access-Control-Request-Method": "GET",
	})
	if denied.Code != http.StatusForbidden {
		t.Fatalf("unlisted preflight = %d, want 403", denied.Code)
	}
	allowed := request(server, http.MethodOptions, "/api/sources", "127.0.0.1:1", "", map[string]string{
		"Origin": "https://dash.example", "Access-Control-Request-Method": "GET",
	})
	if allowed.Code != http.StatusNoContent {
		t.Fatalf("loopback preflight = %d, want 204", allowed.Code)
	}
	if got := allowed.Header().Get("Access-Control-Allow-Origin"); got != "https://dash.example" {
		t.Fatalf("preflight allow-origin = %q, want the configured origin", got)
	}
}

func TestExternalAccessUsesAllowedIPsAndTrustedProxyChain(t *testing.T) {
	server, _ := testServer(t)
	if got := request(server, http.MethodGet, "/api/sources", "203.0.113.9:1", "", nil).Code; got != http.StatusForbidden {
		t.Fatalf("unlisted external client = %d, want 403", got)
	}
	fake := server.service.(*fakeRuntime)
	fake.settings.AllowedIPs = []net.IP{net.ParseIP("203.0.113.9")}
	if got := request(server, http.MethodGet, "/api/sources", "203.0.113.9:1", "", nil).Code; got != http.StatusOK {
		t.Fatalf("allowed external client = %d, want 200", got)
	}
	fake.settings.TrustProxyHeaders = true
	fake.settings.TrustedProxyIPs = []net.IP{net.ParseIP("127.0.0.1")}
	if got := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"X-Forwarded-For": "203.0.113.9, 127.0.0.1"}).Code; got != http.StatusOK {
		t.Fatalf("trusted chain = %d, want 200", got)
	}
	if got := request(server, http.MethodGet, "/api/sources", "127.0.0.1:1", "", map[string]string{"X-Forwarded-For": "198.51.100.4, garbage"}).Code; got != http.StatusForbidden {
		t.Fatalf("malformed chain = %d, want 403", got)
	}
}

func TestGetRoutesAnswerHead(t *testing.T) {
	server, _ := testServer(t)
	for _, path := range []string{"/live", "/api/sources", "/api/status"} {
		if got := request(server, http.MethodHead, path, "127.0.0.1:1", "", nil).Code; got != http.StatusOK {
			t.Fatalf("HEAD %s = %d, want 200", path, got)
		}
	}
}

func TestFrontendRejectsUnsupportedMethods(t *testing.T) {
	server, _ := testServer(t)
	response := request(server, http.MethodPost, "/some/page", "127.0.0.1:1", "", nil)
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST frontend path = %d, want 405", response.Code)
	}
	if got := response.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q, want GET, HEAD", got)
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

func TestStatsOverviewCacheAndETag(t *testing.T) {
	server, _ := testServer(t)
	fake := server.service.(*fakeRuntime)
	target := "/api/stats/overview?date=2020-01-02&interval=5"
	first := request(server, http.MethodGet, target, "127.0.0.1:1", "", nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first overview = %d, want 200", first.Code)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("overview response has no ETag")
	}
	if got := fake.statsCalls.Load(); got != 1 {
		t.Fatalf("stats calls = %d, want 1", got)
	}
	second := request(server, http.MethodGet, target, "127.0.0.1:1", "", nil)
	if second.Code != http.StatusOK || fake.statsCalls.Load() != 1 {
		t.Fatalf("cached overview = %d, calls=%d, want 200/1", second.Code, fake.statsCalls.Load())
	}
	third := request(server, http.MethodGet, target, "127.0.0.1:1", "", map[string]string{"If-None-Match": etag})
	if third.Code != http.StatusNotModified || fake.statsCalls.Load() != 1 {
		t.Fatalf("conditional overview = %d, calls=%d, want 304/1", third.Code, fake.statsCalls.Load())
	}
}

func TestStatsCacheKeepsYesterdayMutableDuringMidnightGrace(t *testing.T) {
	yesterday := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	justAfterMidnight := time.Date(2026, 12, 6, 0, 1, 0, 0, time.UTC)
	if exp := statsCacheExpires(yesterday, justAfterMidnight); exp.IsZero() {
		t.Fatal("yesterday right after midnight was marked immutable before 23:59 flushed")
	}
	afterGrace := time.Date(2026, 12, 6, 0, 5, 0, 0, time.UTC)
	if exp := statsCacheExpires(yesterday, afterGrace); !exp.IsZero() {
		t.Fatalf("yesterday after grace expired at %v, want immutable", exp)
	}
	todayMidday := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	if exp := statsCacheExpires(yesterday, todayMidday); exp.IsZero() {
		t.Fatal("current day was marked immutable")
	}
}
