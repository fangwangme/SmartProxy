package persistence

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/scoring"
)

const fixtureNow = 1_765_000_000.0

func testRestoreParams() RestoreParams {
	params := scoring.Params{
		Prior:       0.05,
		SlowAlpha:   0.12,
		FastAlpha:   0.30,
		HalfLife:    24 * time.Hour,
		RecentLimit: 100,
	}
	return RestoreParams{
		Prior: params.Prior,
		AgeTo: func(stat *domain.ProxyStat, at float64) {
			scoring.AgeTo(stat, params, at)
		},
		Replay: func(stat *domain.ProxyStat, results []domain.Result, at float64) {
			scoring.Replay(stat, params, results, at)
		},
		MaxLatencyMS: 86400000,
		RecentLimit:  100,
		Predefined:   []string{"source1", "source2"},
		Now:          fixtureNow,
		MaxAge:       12 * time.Hour,
	}
}

type expectedFile struct {
	SourceStats map[string]map[string]expectedStat `json:"source_stats"`
}

type expectedStat struct {
	Score            float64  `json:"score"`
	QualitySlow      float64  `json:"quality_slow"`
	QualityFast      float64  `json:"quality_fast"`
	QualityUpdatedTS *float64 `json:"quality_updated_ts"`
	SuccessCount     int64    `json:"success_count"`
	FailureCount     int64    `json:"failure_count"`
	RecentResults    [][3]any `json:"recent_results"`
	AvgLatencyMS     *float64 `json:"avg_latency_ms"`
	LastFeedbackTS   *float64 `json:"last_feedback_ts"`
	HandoutCount     int64    `json:"handout_count"`
	LastHandedOutTS  *float64 `json:"last_handed_out_ts"`
}

func TestRestoreV338Backup(t *testing.T) {
	stats, summary, err := Restore("../../testdata/backup/python-v3.3.8.json", testRestoreParams())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Status != "success" {
		t.Fatalf("restore status = %q (%s)", summary.Status, summary.Message)
	}
	data, err := os.ReadFile("../../testdata/backup/python-v3.3.8.expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected expectedFile
	if err := json.Unmarshal(data, &expected); err != nil {
		t.Fatal(err)
	}
	for source, proxies := range expected.SourceStats {
		gotSource, ok := stats[source]
		if !ok {
			t.Fatalf("source %s missing", source)
		}
		for proxy, want := range proxies {
			got, ok := gotSource[proxy]
			if !ok {
				t.Fatalf("proxy %s/%s missing", source, proxy)
			}
			if !closeEnough(got.Score, want.Score) ||
				!closeEnough(got.QualitySlow, want.QualitySlow) ||
				!closeEnough(got.QualityFast, want.QualityFast) ||
				!sameFloat(got.QualityUpdatedTS, want.QualityUpdatedTS) ||
				got.SuccessCount != want.SuccessCount ||
				got.FailureCount != want.FailureCount ||
				!sameFloat(got.AvgLatencyMS, want.AvgLatencyMS) ||
				!sameFloat(got.LastFeedbackTS, want.LastFeedbackTS) ||
				got.HandoutCount != want.HandoutCount ||
				!sameFloat(got.LastHandedOutTS, want.LastHandedOutTS) ||
				!sameResults(got.RecentResults, want.RecentResults) {
				t.Fatalf("%s/%s restored mismatch:\ngot  %+v\nwant %+v", source, proxy, got, want)
			}
		}
	}
}

func TestWriteRestoreRoundTrip(t *testing.T) {
	stats, _, err := Restore("../../testdata/backup/python-v3.3.8.json", testRestoreParams())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "backup.json")
	now := time.Unix(int64(fixtureNow), 0).UTC()
	if _, _, err := Write(t.Context(), path, stats, now); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	indented, err := os.Stat("../../testdata/backup/python-v3.3.8.json")
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() >= indented.Size() {
		t.Fatalf("Go backup is not compact: %d bytes vs indented %d", info.Size(), indented.Size())
	}
	restored, summary, err := Restore(path, testRestoreParams())
	if err != nil {
		t.Fatal(err)
	}
	if summary.Status != "success" {
		t.Fatalf("round-trip restore status = %q", summary.Status)
	}
	for source, proxies := range stats {
		for proxy, want := range proxies {
			got := restored[source][proxy]
			if !reflect.DeepEqual(normalizeForCompare(got), normalizeForCompare(want)) {
				t.Fatalf("%s/%s round trip mismatch:\ngot  %+v\nwant %+v", source, proxy, got, want)
			}
		}
	}
}

func normalizeForCompare(stat domain.ProxyStat) domain.ProxyStat {
	stat.Leases = nil
	return stat
}

func sameFloat(left, right *float64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return closeEnough(*left, *right)
}

func closeEnough(left, right float64) bool {
	return math.Abs(left-right) <= 1e-9*math.Max(1, math.Abs(right))
}

func sameResults(left []domain.Result, right [][3]any) bool {
	if len(left) != len(right) {
		return false
	}
	for index, result := range left {
		if !closeEnough(result.TS, right[index][0].(float64)) {
			return false
		}
		if result.Success != right[index][1].(bool) {
			return false
		}
		switch latency := right[index][2].(type) {
		case nil:
			if result.Latency != nil {
				return false
			}
		case float64:
			if result.Latency == nil || !closeEnough(*result.Latency, latency) {
				return false
			}
		}
	}
	return true
}
