package routing

import (
	"fmt"
	"testing"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func proxyURL(index int) string {
	return fmt.Sprintf("http://192.0.2.%d:9000", index+1)
}

func TestSmallPoolKeepsProportionalExploration(t *testing.T) {
	stats := map[string]*domain.ProxyStat{}
	active := map[string]struct{}{}
	for index := 0; index < 11; index++ {
		proxy := proxyURL(index)
		active[proxy] = struct{}{}
		stats[proxy] = &domain.ProxyStat{Score: 5}
	}
	shape := domain.Shape{CandidatePoolSize: 300, ExplorationSlots: 30, SoftmaxTemperature: 14, SelectionStrategy: "uniform"}
	draw := BuildPool("source", stats, active, nil, nil, 5, shape)
	if len(draw.Ranked) != 10 || len(draw.Exploring) != 1 {
		t.Fatalf("11 visible with pool 300 / exploration 30: ranked=%d exploring=%d, want 10/1",
			len(draw.Ranked), len(draw.Exploring))
	}
	if len(draw.Pool) != 11 {
		t.Fatalf("pool = %d, want every visible proxy", len(draw.Pool))
	}
	if draw.ExplorationShare != 1.0/11.0 {
		t.Fatalf("exploration share = %v, want the exploration slots over cap", draw.ExplorationShare)
	}
}

func TestSmallPoolSingleProxyIsRanked(t *testing.T) {
	proxy := proxyURL(0)
	stats := map[string]*domain.ProxyStat{proxy: {Score: 5}}
	active := map[string]struct{}{proxy: {}}
	shape := domain.Shape{CandidatePoolSize: 300, ExplorationSlots: 30, SoftmaxTemperature: 14, SelectionStrategy: "uniform"}
	draw := BuildPool("source", stats, active, nil, nil, 5, shape)
	if len(draw.Ranked) != 1 || len(draw.Exploring) != 0 {
		t.Fatalf("single proxy: ranked=%d exploring=%d, want 1/0", len(draw.Ranked), len(draw.Exploring))
	}
}

func TestExplorationAtOrAbovePoolSizeFillsByRotation(t *testing.T) {
	stats := map[string]*domain.ProxyStat{}
	active := map[string]struct{}{}
	for index := 0; index < 5; index++ {
		proxy := proxyURL(index)
		active[proxy] = struct{}{}
		stats[proxy] = &domain.ProxyStat{Score: 5}
	}
	shape := domain.Shape{CandidatePoolSize: 3, ExplorationSlots: 3, SoftmaxTemperature: 14, SelectionStrategy: "uniform"}
	draw := BuildPool("source", stats, active, nil, nil, 5, shape)
	if len(draw.Ranked) != 0 || len(draw.Exploring) != 3 {
		t.Fatalf("exploration >= pool size: ranked=%d exploring=%d, want 0/3", len(draw.Ranked), len(draw.Exploring))
	}
}

func TestRankingPrefersScoreThenLiveSet(t *testing.T) {
	live := "http://192.0.2.1:9000"
	reserve := "http://192.0.2.2:9000"
	stats := map[string]*domain.ProxyStat{
		live:    {Score: 5},
		reserve: {Score: 5},
	}
	active := map[string]struct{}{live: {}}
	shape := domain.Shape{CandidatePoolSize: 2, ExplorationSlots: 0, SoftmaxTemperature: 14, SelectionStrategy: "uniform"}
	draw := BuildPool("source", stats, active, []string{reserve}, nil, 5, shape)
	if len(draw.Ranked) != 2 || draw.Ranked[0] != live {
		t.Fatalf("tie order = %v, want the live proxy first", draw.Ranked)
	}
}

func TestPremiumSourceTieIsDeterministic(t *testing.T) {
	proxy := "http://192.0.2.1:8080"
	stat := &domain.ProxyStat{Score: 9, SuccessCount: 10}
	stats := map[string]map[string]*domain.ProxyStat{
		"zeta":  {proxy: stat},
		"alpha": {proxy: stat},
	}
	active := map[string]struct{}{proxy: {}}
	for attempt := 0; attempt < 20; attempt++ {
		entries := BuildPremiumList(stats, active, 1, 5, 10)
		if len(entries) != 1 || entries[0].Source != "alpha" {
			t.Fatalf("premium entry = %+v, want the lexicographically first source", entries)
		}
	}
}
