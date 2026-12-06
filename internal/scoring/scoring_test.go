package scoring

import (
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

type vectorFile struct {
	Now   float64 `json:"now"`
	Cases []struct {
		Name     string   `json:"name"`
		Events   [][2]any `json:"events"`
		Expected struct {
			Score       float64 `json:"score"`
			QualitySlow float64 `json:"quality_slow"`
			QualityFast float64 `json:"quality_fast"`
		} `json:"expected"`
	} `json:"cases"`
}

func defaultParams() Params {
	return Params{
		Prior:       0.05,
		SlowAlpha:   0.12,
		FastAlpha:   0.30,
		HalfLife:    24 * time.Hour,
		RecentLimit: 100,
	}
}

func TestPythonGoldenVectors(t *testing.T) {
	data, err := os.ReadFile("../../testdata/scoring/python-v3.3.8.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors vectorFile
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	params := defaultParams()
	for _, testCase := range vectors.Cases {
		stat := NewStat(params)
		for _, event := range testCase.Events {
			offset := event[0].(float64)
			success := event[1].(bool)
			Update(&stat, params, success, vectors.Now+offset)
		}
		AgeTo(&stat, params, vectors.Now)
		if !closeEnough(stat.Score, testCase.Expected.Score) ||
			!closeEnough(stat.QualitySlow, testCase.Expected.QualitySlow) ||
			!closeEnough(stat.QualityFast, testCase.Expected.QualityFast) {
			t.Errorf("%s: got slow=%v fast=%v score=%v, want slow=%v fast=%v score=%v",
				testCase.Name, stat.QualitySlow, stat.QualityFast, stat.Score,
				testCase.Expected.QualitySlow, testCase.Expected.QualityFast, testCase.Expected.Score)
		}
	}
}

func TestSpecScoreTable(t *testing.T) {
	params := defaultParams()
	now := 1_000_000.0
	cases := []struct {
		name    string
		success int
		failure int
		want    float64
	}{
		{name: "untried", want: 5.00},
		{name: "one failure", failure: 1, want: 3.50},
		{name: "two failures", failure: 2, want: 2.45},
		{name: "one success", success: 1, want: 16.40},
	}
	for _, testCase := range cases {
		stat := NewStat(params)
		for index := 0; index < testCase.success; index++ {
			Update(&stat, params, true, now)
		}
		for index := 0; index < testCase.failure; index++ {
			Update(&stat, params, false, now)
		}
		if math.Abs(stat.Score-testCase.want) > 0.005 {
			t.Errorf("%s: score = %.4f, want %.2f", testCase.name, stat.Score, testCase.want)
		}
	}
}

func TestAgeToNeverScoredLeavesPrior(t *testing.T) {
	params := defaultParams()
	stat := NewStat(params)
	AgeTo(&stat, params, 5_000_000)
	if stat.QualitySlow != params.Prior || stat.QualityFast != params.Prior || stat.QualityUpdatedTS != nil {
		t.Fatalf("aging an untried stat changed it: %+v", stat)
	}
}

func TestReplayRebuildsFromRawResults(t *testing.T) {
	params := defaultParams()
	now := 1_000_000.0
	results := []domain.Result{
		{TS: now - 300, Success: true, Latency: nil},
		{TS: now - 100, Success: false, Latency: nil},
	}
	stat := NewStat(params)
	Replay(&stat, params, results, now)
	if stat.QualityUpdatedTS == nil || *stat.QualityUpdatedTS != now {
		t.Fatalf("replay did not age to now: %+v", stat)
	}
	if stat.Score <= params.Prior*100 || stat.Score >= 16.4 {
		t.Fatalf("replay score %v outside the expected mixed range", stat.Score)
	}
}

func closeEnough(left, right float64) bool {
	return math.Abs(left-right) <= 1e-9*math.Max(1, math.Abs(right))
}

type replayFixture struct {
	Events [][2]any `json:"events"`
}

func TestReplayFixtureOrdersLearning(t *testing.T) {
	data, err := os.ReadFile("../../testdata/proxy_learning_replay.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture replayFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	params := defaultParams()
	now := 1_000_000.0
	results := map[string][]domain.Result{}
	for index, event := range fixture.Events {
		proxy := event[0].(string)
		success := event[1].(bool)
		results[proxy] = append(results[proxy], domain.Result{TS: now + float64(index), Success: success})
	}
	scores := map[string]float64{}
	for proxy, proxyResults := range results {
		stat := NewStat(params)
		Replay(&stat, params, proxyResults, now+float64(len(fixture.Events))+1)
		scores[proxy] = stat.Score
	}
	if !(scores["proxy-good"] > scores["proxy-mixed"] && scores["proxy-mixed"] > scores["proxy-bad"]) {
		t.Fatalf("replay ordering = %v, want good > mixed > bad", scores)
	}
}
