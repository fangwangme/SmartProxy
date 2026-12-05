package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

const statsDate = "2026-08-31"

func TestTimeseriesEmitsNullEmptySlotsAndAbsoluteTimestamps(t *testing.T) {
	server, _ := testServer(t)
	fake := server.service.(*fakeRuntime)
	fake.statsRows = []domain.MinuteStat{{
		Minute:  time.Date(2026, 8, 31, 1, 0, 0, 0, time.Local),
		Source:  "default",
		Success: 9,
		Failure: 1,
	}}
	response := request(server, http.MethodGet, "/api/stats/timeseries?source=default&date="+statsDate+"&interval=60", "127.0.0.1:1", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("timeseries = %d: %s", response.Code, response.Body.String())
	}
	var points []timeseriesPoint
	if err := json.Unmarshal(response.Body.Bytes(), &points); err != nil {
		t.Fatal(err)
	}
	if len(points) != 24 {
		t.Fatalf("points = %d, want 24", len(points))
	}
	busy := points[1]
	if busy.Time != "01:00" || busy.SuccessRate == nil || *busy.SuccessRate != 90 || busy.TotalRequests != 10 || busy.SuccessCount != 9 {
		t.Fatalf("busy slot = %+v", busy)
	}
	if busy.TS == "" {
		t.Fatal("busy slot has no absolute ts")
	}
	if _, err := time.Parse(time.RFC3339, busy.TS); err != nil {
		t.Fatalf("ts %q is not RFC 3339: %v", busy.TS, err)
	}
	empty := points[5]
	if empty.Time != "05:00" || empty.SuccessRate != nil || empty.TotalRequests != 0 || empty.SuccessCount != 0 {
		t.Fatalf("empty slot = %+v", empty)
	}
}

func TestOverviewFallsBackToConfiguredSourcesWhenThereIsNoTraffic(t *testing.T) {
	server, _ := testServer(t)
	response := request(server, http.MethodGet, "/api/stats/overview?date="+statsDate+"&interval=60", "127.0.0.1:1", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("overview = %d: %s", response.Code, response.Body.String())
	}
	var payload struct {
		Sources []overviewSource `json:"sources"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Sources) != 1 || payload.Sources[0].Source != "default" {
		t.Fatalf("sources = %+v", payload.Sources)
	}
	if len(payload.Sources[0].Timeseries) != 24 {
		t.Fatalf("points = %d, want 24", len(payload.Sources[0].Timeseries))
	}
	for _, point := range payload.Sources[0].Timeseries {
		if point.SuccessRate != nil {
			t.Fatalf("idle slot has a success rate: %+v", point)
		}
	}
}

func TestStatsBackendFailureKeepsTheStatusErrorShape(t *testing.T) {
	server, _ := testServer(t)
	server.service.(*fakeRuntime).statsErr = errors.New("database down")
	for _, path := range []string{
		"/api/stats/daily?source=default&date=" + statsDate,
		"/api/stats/timeseries?source=default&date=" + statsDate,
		"/api/stats/overview?date=" + statsDate,
	} {
		response := request(server, http.MethodGet, path, "127.0.0.1:1", "", nil)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s = %d, want 503", path, response.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != "error" || body["error"] != "Statistics backend unavailable." {
			t.Fatalf("%s body = %+v", path, body)
		}
	}
}

func TestStatsRejectUnknownIntervals(t *testing.T) {
	server, _ := testServer(t)
	for _, path := range []string{
		"/api/stats/timeseries?source=default&date=" + statsDate + "&interval=10",
		"/api/stats/overview?date=" + statsDate + "&interval=10",
	} {
		if got := request(server, http.MethodGet, path, "127.0.0.1:1", "", nil).Code; got != http.StatusBadRequest {
			t.Fatalf("%s = %d, want 400", path, got)
		}
	}
}

func TestStatsTreatMalformedIntervalAsTheDefault(t *testing.T) {
	// v3.3.8 read interval with Flask's type=int, which falls back to 5 when
	// the conversion fails instead of refusing the request.
	server, _ := testServer(t)
	for _, path := range []string{
		"/api/stats/timeseries?source=default&date=" + statsDate + "&interval=abc",
		"/api/stats/overview?date=" + statsDate + "&interval=abc",
	} {
		if got := request(server, http.MethodGet, path, "127.0.0.1:1", "", nil).Code; got != http.StatusOK {
			t.Fatalf("%s = %d, want 200", path, got)
		}
	}
}

func TestStatsAcceptUnpaddedDates(t *testing.T) {
	server, _ := testServer(t)
	response := request(server, http.MethodGet, "/api/stats/timeseries?source=default&date=2026-8-31&interval=60", "127.0.0.1:1", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("unpadded date = %d: %s", response.Code, response.Body.String())
	}
}
