package routing

import (
	"fmt"
	"slices"
	"testing"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func proxyURL(index int) string {
	return fmt.Sprintf("http://192.0.2.%d:9000", index+1)
}

func TestSupportsSocksFiltersPoolAndPremium(t *testing.T) {
	httpProxy := "http://192.0.2.1:8080"
	socks5Proxy := "socks5://192.0.2.2:1080"
	socks4Proxy := "socks4://192.0.2.3:1080"
	active := map[string]struct{}{
		httpProxy:   {},
		socks5Proxy: {},
		socks4Proxy: {},
	}
	stats := map[string]*domain.ProxyStat{
		httpProxy:   {Score: 9},
		socks5Proxy: {Score: 10},
		socks4Proxy: {Score: 8},
	}
	allowSocks := true
	denySocks := false
	shape := domain.Shape{
		CandidatePoolSize:  10,
		ExplorationSlots:   0,
		SoftmaxTemperature: 14,
		SelectionStrategy:  "uniform",
		SupportsSocks:      &allowSocks,
		Overrides: map[string]domain.Override{
			"nosocks": {SupportsSocks: &denySocks},
		},
	}

	denied := BuildPool("nosocks", stats, active, nil, nil, 5, shape)
	if len(denied.Pool) != 1 || denied.Pool[0] != httpProxy {
		t.Fatalf("nosocks pool = %v, want only %s", denied.Pool, httpProxy)
	}
	allowed := BuildPool("allow", stats, active, nil, nil, 5, shape)
	if !slices.Contains(allowed.Pool, socks5Proxy) || !slices.Contains(allowed.Pool, socks4Proxy) {
		t.Fatalf("allow pool = %v, want both socks proxies", allowed.Pool)
	}

	premiumStats := map[string]map[string]*domain.ProxyStat{
		"nosocks": {
			httpProxy:   {Score: 9, SuccessCount: 10},
			socks5Proxy: {Score: 10, SuccessCount: 10},
		},
		"allow": {
			socks5Proxy: {Score: 10, SuccessCount: 10},
		},
	}
	premium := BuildPremiumList(premiumStats, active, 1, 5, 10, shape)
	byProxy := map[string]string{}
	for _, entry := range premium {
		byProxy[entry.Proxy] = entry.Source
	}
	if byProxy[httpProxy] != "nosocks" {
		t.Fatalf("premium http source = %q, want nosocks", byProxy[httpProxy])
	}
	if byProxy[socks5Proxy] != "allow" {
		t.Fatalf("premium socks source = %q, want allow", byProxy[socks5Proxy])
	}
	if _, ok := byProxy[socks4Proxy]; ok {
		t.Fatalf("premium = %v, want no socks4 entry", premium)
	}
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
		entries := BuildPremiumList(stats, active, 1, 5, 10, domain.Shape{})
		if len(entries) != 1 || entries[0].Source != "alpha" {
			t.Fatalf("premium entry = %+v, want the lexicographically first source", entries)
		}
	}
}
