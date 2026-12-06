package state

import (
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scoring"
)

func testParams() Params {
	return Params{
		Scoring: scoring.Params{
			Prior:       0.05,
			SlowAlpha:   0.12,
			FastAlpha:   0.30,
			HalfLife:    24 * time.Hour,
			RecentLimit: 100,
		},
		Shape: domain.Shape{
			CandidatePoolSize:     300,
			ExplorationSlots:      30,
			SoftmaxTemperature:    14,
			SelectionStrategy:     "uniform",
			SelectionWeightFloor:  1,
			TopTierLoadPercentage: 50,
		},
		Baseline:          5,
		PremiumMinUsage:   0,
		PremiumPoolSize:   20,
		TopTierSize:       100,
		MaxPoolSize:       200,
		StatsMultiplier:   20,
		InflightTimeout:   120 * time.Second,
		DedupTTL:          300 * time.Second,
		DedupCap:          100000,
		PredefinedSources: []string{"source1", "source2"},
		DefaultSource:     "source1",
		Outage: OutageParams{
			Enabled:       true,
			WindowSize:    20,
			WindowMaxSize: 200,
			MinDistinct:   10,
			FalsePositive: 0.001,
			BaselineAlpha: 0.2,
			HealthyRatio:  0.5,
			FailureRatio:  0.1,
			RecoveryRatio: 0.3,
		},
	}
}

func testBuilder(view View) domain.Snapshot {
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

func testStore(t *testing.T) (*Store, *float64) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := New(testParams(), logger, testBuilder, routing.Draw)
	clock := 1_000_000.0
	store.SetClock(func() float64 { return clock })
	return store, &clock
}

func feed(st *Store, source, proxy string, status int) FeedbackResult {
	return st.ProcessFeedback(source, proxy, status, nil, "", "")
}

func TestLeaseOnNeverScoredProxySurvivesPoolSync(t *testing.T) {
	store, clock := testStore(t)
	proxy := "http://192.0.2.10:8080"
	store.ApplySync(nil, []string{proxy}, *clock)
	handout := store.Handout("source1")
	if handout == nil || handout.Proxy != proxy {
		t.Fatalf("handout = %+v, want the reserve proxy", handout)
	}
	*clock += 30
	// The sync ages every stat and sweeps leases; it must not run restore
	// normalization on a live stat, which v3.3.8 used to do.
	store.ApplySync(nil, []string{proxy}, *clock)

	result := store.ProcessFeedback("source1", proxy, 100, nil, "", handout.HandoutID)
	if result.Outcome != FeedbackAccepted {
		t.Fatalf("feedback outcome = %v, want accepted", result.Outcome)
	}
	if counters := store.Counters(); counters.Unmatched != 0 {
		t.Fatalf("unmatched = %d, want 0 after the lease survived the sync", counters.Unmatched)
	}
	stat, ok := statOf(store, "source1", proxy)
	if !ok || stat.SuccessCount != 1 {
		t.Fatalf("stat = %+v, want one success", stat)
	}
}

func TestUnmatchedCountsUnknownProxyAndWrongSource(t *testing.T) {
	store, clock := testStore(t)
	proxy := "http://192.0.2.11:8080"
	store.ApplySync(nil, []string{proxy}, *clock)
	if store.Handout("source1") == nil {
		t.Fatal("expected a handout")
	}

	// Wrong source: the proxy is only tracked in source1.
	if result := feed(store, "source2", proxy, 100); result.Outcome != FeedbackAccepted {
		t.Fatalf("wrong-source feedback outcome = %v", result.Outcome)
	}
	// Unknown proxy, scored.
	if result := feed(store, "source1", "http://192.0.2.99:1", 4); result.Outcome != FeedbackAccepted {
		t.Fatalf("unknown-proxy feedback outcome = %v", result.Outcome)
	}
	// Unknown proxy, unscored status.
	if result := feed(store, "source1", "http://192.0.2.98:1", 0); result.Outcome != FeedbackUnscored {
		t.Fatalf("unscored feedback outcome = %v", result.Outcome)
	}
	if counters := store.Counters(); counters.Unmatched != 3 {
		t.Fatalf("unmatched = %d, want 3", counters.Unmatched)
	}
}

func sharedProxies() []string {
	proxies := make([]string, 10)
	for index := range proxies {
		proxies[index] = fmt.Sprintf("http://198.51.100.%d:3128", index+1)
	}
	return proxies
}

func activeSet(proxies []string) map[string]struct{} {
	active := make(map[string]struct{}, len(proxies))
	for _, proxy := range proxies {
		active[proxy] = struct{}{}
	}
	return active
}

func statOf(store *Store, source, proxy string) (domain.ProxyStat, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	stat := store.statsPool(source)[proxy]
	if stat == nil {
		return domain.ProxyStat{}, false
	}
	return stat.Clone(), true
}

func statsFingerprint(store *Store, source string) map[string]domain.ProxyStat {
	store.mu.Lock()
	defer store.mu.Unlock()
	stats := make(map[string]domain.ProxyStat, len(store.statsPool(source)))
	for proxy, stat := range store.statsPool(source) {
		copied := stat.Clone()
		copied.Leases = nil
		stats[proxy] = copied
	}
	return stats
}

func premiumSet(store *Store) map[string]string {
	store.mu.Lock()
	defer store.mu.Unlock()
	set := map[string]string{}
	for _, entry := range store.premium {
		set[entry.Proxy] = entry.Source
	}
	return set
}

func TestPremiumRollbackSkipsSocksForNoSocksSource(t *testing.T) {
	store, _ := testStore(t)
	denySocks := false
	store.p.Shape.Overrides = map[string]domain.Override{
		"source1": {SupportsSocks: &denySocks},
	}
	proxy := "socks5://192.0.2.99:1080"
	guard := &guard{removedPremium: []domain.PremiumEntry{{Proxy: proxy, Source: "source1", Score: 10}}}

	store.mu.Lock()
	store.statsPool("source1")[proxy] = &domain.ProxyStat{Score: 10, SuccessCount: 10}
	store.active[proxy] = struct{}{}
	store.premium = nil
	store.premiumByProxy = map[string]string{}
	store.syncPremiumAfterRollbackLocked(guard)
	store.mu.Unlock()

	if got := premiumSet(store); len(got) != 0 {
		t.Fatalf("premium list = %v, want the socks entry filtered out", got)
	}
}

func TestOutageRollbackCoversEverySourceAndPremium(t *testing.T) {
	store, _ := testStore(t)
	proxies := sharedProxies()
	now := 1_000_000.0
	store.ApplySync(activeSet(proxies), nil, now)

	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source1", proxy, 100)
		}
	}
	store.RefreshPools(now)
	if len(premiumSet(store)) == 0 {
		t.Fatal("expected the healthy window to populate the premium list")
	}
	beforeSource2 := statsFingerprint(store, "source2")
	beforeSource1 := statsFingerprint(store, "source1")
	beforePremium := premiumSet(store)

	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			store.ProcessFeedback("source1", proxy, 4, nil, "dead", "")
		}
	}
	if !store.GuardStates()["source1"].Active {
		t.Fatal("source1 guard did not activate")
	}
	if got := statsFingerprint(store, "source2"); !reflect.DeepEqual(got, beforeSource2) {
		t.Fatalf("source2 changed across the rolled-back window")
	}
	if got := statsFingerprint(store, "source1"); !reflect.DeepEqual(got, beforeSource1) {
		for proxy, old := range beforeSource1 {
			new := got[proxy]
			if !reflect.DeepEqual(old, new) {
				t.Fatalf("source1 %s changed:\nold=%+v\nnew=%+v", proxy, old, new)
			}
		}
	}
	if got := premiumSet(store); !reflect.DeepEqual(got, beforePremium) {
		t.Fatalf("premium list = %v, want %v", got, beforePremium)
	}
}

func TestDeadReportNeverMutatesSourceWithActiveGuard(t *testing.T) {
	store, _ := testStore(t)
	proxies := sharedProxies()
	now := 1_000_000.0
	store.ApplySync(activeSet(proxies), nil, now)

	// Activate source1, then recover it.
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source1", proxy, 100)
		}
	}
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			store.ProcessFeedback("source1", proxy, 4, nil, "dead", "")
		}
	}
	if !store.GuardStates()["source1"].Active {
		t.Fatal("source1 guard did not activate")
	}
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source1", proxy, 100)
		}
	}
	if store.GuardStates()["source1"].Active {
		t.Fatal("source1 guard did not recover")
	}

	// Activate source2's guard through its own healthy and failure windows.
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source2", proxy, 100)
		}
	}
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			store.ProcessFeedback("source2", proxy, 4, nil, "dead", "")
		}
	}
	if !store.GuardStates()["source2"].Active {
		t.Fatal("source2 guard did not activate")
	}
	before := statsFingerprint(store, "source2")

	// source1 is healthy again and fans a dead report out to every source; the
	// paused source must stay frozen.
	store.ProcessFeedback("source1", proxies[0], 4, nil, "dead", "")
	if got := statsFingerprint(store, "source2"); !reflect.DeepEqual(got, before) {
		t.Fatal("a dead fan-out mutated source2 while its guard was active")
	}
}

func TestHandoutDuplicateAndMismatch(t *testing.T) {
	store, clock := testStore(t)
	proxy := "http://192.0.2.12:8080"
	store.ApplySync(map[string]struct{}{proxy: {}}, nil, *clock)
	handout := store.Handout("source1")
	if handout == nil {
		t.Fatal("expected a handout")
	}
	if result := store.ProcessFeedback("source1", proxy, 100, nil, "", handout.HandoutID); result.Outcome != FeedbackAccepted {
		t.Fatalf("first report outcome = %v", result.Outcome)
	}
	if result := store.ProcessFeedback("source1", proxy, 100, nil, "", handout.HandoutID); result.Outcome != FeedbackDuplicate {
		t.Fatalf("repeated report outcome = %v, want duplicate", result.Outcome)
	}
	second := store.Handout("source1")
	if second == nil {
		t.Fatal("expected a second handout")
	}
	if result := store.ProcessFeedback("source2", proxy, 100, nil, "", second.HandoutID); result.Outcome != FeedbackMismatch {
		t.Fatalf("mismatched report outcome = %v, want mismatch", result.Outcome)
	}
	third := store.Handout("source1")
	if third == nil {
		t.Fatal("expected a third handout")
	}
	*clock += 400 // past proxy_inflight_timeout_seconds
	if result := store.ProcessFeedback("source1", proxy, 100, nil, "", third.HandoutID); result.Outcome != FeedbackAccepted {
		t.Fatalf("expired-id report outcome = %v, want accepted as a first report", result.Outcome)
	}
	if counters := store.Counters(); counters.Duplicate != 1 || counters.Mismatch != 1 || counters.Unmatched != 1 {
		t.Fatalf("duplicate=%d mismatch=%d unmatched=%d, want 1/1/1", counters.Duplicate, counters.Mismatch, counters.Unmatched)
	}
}

func TestReloadDisablingOutageGuardResumesScoring(t *testing.T) {
	store, _ := testStore(t)
	proxies := sharedProxies()
	now := 1_000_000.0
	store.ApplySync(activeSet(proxies), nil, now)
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source1", proxy, 100)
		}
	}
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			store.ProcessFeedback("source1", proxy, 4, nil, "dead", "")
		}
	}
	if !store.GuardStates()["source1"].Active {
		t.Fatal("source1 guard did not activate")
	}
	before, _ := statOf(store, "source1", proxies[0])

	params := testParams()
	params.Outage.Enabled = false
	store.ApplyReload(params, nil, now)
	feed(store, "source1", proxies[0], 100)
	after, _ := statOf(store, "source1", proxies[0])
	if after.SuccessCount != before.SuccessCount+1 {
		t.Fatalf("success count %d -> %d; disabled guard kept scoring paused", before.SuccessCount, after.SuccessCount)
	}
	if store.GuardStates()["source1"].Active {
		t.Fatal("disabled guard is still active after reload")
	}
}

func TestReloadDisablingOutageGuardDropsArmedJournal(t *testing.T) {
	store, _ := testStore(t)
	proxies := sharedProxies()
	now := 1_000_000.0
	store.ApplySync(activeSet(proxies), nil, now)
	for round := 0; round < 2; round++ {
		for _, proxy := range proxies {
			feed(store, "source1", proxy, 100)
		}
	}

	params := testParams()
	params.Outage.Enabled = false
	store.ApplyReload(params, nil, now)
	feed(store, "source1", proxies[0], 100)
	current, _ := statOf(store, "source1", proxies[0])
	backup := store.CopyForBackup()["source1"][proxies[0]]
	if backup.SuccessCount != current.SuccessCount {
		t.Fatalf("backup success=%d current=%d; disabled guard still rolled back the journal", backup.SuccessCount, current.SuccessCount)
	}
}

func TestValidationFailureRemainsServableUntilSync(t *testing.T) {
	store, clock := testStore(t)
	proxy := "http://192.0.2.203:8080"
	store.ApplySync(map[string]struct{}{proxy: {}}, nil, *clock)
	store.ApplyActiveDelta(nil, []string{proxy}, *clock)
	handout := store.Handout("source1")
	if handout == nil || handout.Proxy != proxy {
		t.Fatalf("handout after a failed validation = %+v, want the proxy from reserve", handout)
	}
}

func TestPublishPremiumKeepsThePremiumListInTheSnapshot(t *testing.T) {
	store, clock := testStore(t)
	store.ApplySync(nil, nil, *clock)
	store.mu.Lock()
	store.premium = []domain.PremiumEntry{{Proxy: "http://192.0.2.30:8080", Source: "source1", Score: 10}}
	store.publishPremiumLocked()
	store.mu.Unlock()
	snapshot := store.Snapshot()
	if snapshot == nil || len(snapshot.Premium) != 1 || snapshot.Premium[0].Proxy != "http://192.0.2.30:8080" {
		t.Fatalf("snapshot premium = %+v", snapshot)
	}
}

func TestTruncationKeepsAStatWithAnOpenLease(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	params := testParams()
	// One retained stat per source makes the trim run after the second sync.
	params.MaxPoolSize = 1
	params.StatsMultiplier = 1
	store := New(params, logger, testBuilder, routing.Draw)
	clock := 1_000_000.0
	store.SetClock(func() float64 { return clock })

	leased := "http://192.0.2.210:8080"
	other := "http://192.0.2.211:8080"
	store.ApplySync(map[string]struct{}{leased: {}}, nil, clock)
	handout := store.Handout("source1")
	if handout == nil || handout.Proxy != leased {
		t.Fatalf("handout = %+v, want %s", handout, leased)
	}
	// Drop the proxy from the servable sets; only its outstanding lease keeps
	// the stat alive through the trim.
	store.ApplySync(map[string]struct{}{other: {}}, nil, clock)
	if _, ok := statOf(store, "source1", leased); !ok {
		t.Fatal("truncation evicted the stat of an outstanding handout")
	}
	result := store.ProcessFeedback("source1", leased, 100, nil, "", handout.HandoutID)
	if result.Outcome != FeedbackAccepted {
		t.Fatalf("feedback outcome = %v, want accepted", result.Outcome)
	}
	stat, ok := statOf(store, "source1", leased)
	if !ok || stat.SuccessCount != 1 {
		t.Fatalf("stat = %+v, want one scored success", stat)
	}
}

func TestReloadDropsLeasesOfRemovedSources(t *testing.T) {
	store, clock := testStore(t)
	proxy := "http://192.0.2.212:8080"
	store.ApplySync(map[string]struct{}{proxy: {}}, nil, *clock)
	handout := store.Handout("source1")
	if handout == nil {
		t.Fatal("expected a handout")
	}

	params := testParams()
	params.PredefinedSources = []string{"source2"}
	params.DefaultSource = "source2"
	store.ApplyReload(params, nil, *clock)

	store.mu.Lock()
	leases := len(store.leases)
	store.mu.Unlock()
	if leases != 0 {
		t.Fatalf("leases after removing their source = %d, want 0", leases)
	}
	// source1 is normalized to the default source2; the removed lease is
	// unknown, not a mismatch against a source that no longer exists.
	result := store.ProcessFeedback("source1", proxy, 100, nil, "", handout.HandoutID)
	if result.Outcome != FeedbackAccepted {
		t.Fatalf("feedback outcome = %v, want accepted as a first report", result.Outcome)
	}
	if counters := store.Counters(); counters.Mismatch != 0 || counters.Unmatched != 1 {
		t.Fatalf("mismatch=%d unmatched=%d, want 0/1", counters.Mismatch, counters.Unmatched)
	}
}

func TestDedupRingStaysBoundedWhenIdsExpire(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	params := testParams()
	params.DedupCap = 4
	store := New(params, logger, testBuilder, routing.Draw)
	now := 1_000_000.0

	store.mu.Lock()
	for index := 0; index < params.DedupCap; index++ {
		store.addDedupLocked(fmt.Sprintf("id-%d", index), now)
	}
	store.mu.Unlock()

	now += params.DedupTTL.Seconds() + 1
	store.mu.Lock()
	if store.isDuplicateLocked("id-0", now) {
		t.Fatal("an id past its TTL was reported as a duplicate")
	}
	store.addDedupLocked("new-id", now)
	ring, entries := store.dedupCount, len(store.dedup)
	store.mu.Unlock()
	if ring > params.DedupCap || entries > params.DedupCap {
		t.Fatalf("dedup ring/map = %d/%d, want at most %d", ring, entries, params.DedupCap)
	}
}

func TestFeedbackBufferDropsTheOldestMinutesBeyondRetention(t *testing.T) {
	store, clock := testStore(t)
	startMinute := int64(*clock) / 60
	for offset := 0; offset <= feedbackBufferMaxMinutes; offset++ {
		*clock = float64((startMinute + int64(offset)) * 60)
		if result := feed(store, "source1", "192.0.2.10:8080", 100); result.Outcome != FeedbackAccepted {
			t.Fatalf("minute %d: outcome = %v, want accepted", offset, result.Outcome)
		}
	}

	entries, _ := store.BufferStats(*clock)
	if entries != feedbackBufferMaxMinutes {
		t.Fatalf("buffer entries = %d, want %d", entries, feedbackBufferMaxMinutes)
	}
	dropped, droppedSuccess, droppedFailure := store.BufferDropped()
	if dropped != 1 || droppedSuccess != 1 || droppedFailure != 0 {
		t.Fatalf("dropped = %d (%d success, %d failure), want 1 (1 success, 0 failure)",
			dropped, droppedSuccess, droppedFailure)
	}

	// Drain the buffer: the dropped minute cannot reach the database, the
	// retained minutes still can.
	_, records := store.PrepareFlush(true, *clock)
	for _, record := range records {
		if record.Minute == startMinute {
			t.Fatalf("flush still contains the dropped minute %d", startMinute)
		}
	}
	if len(records) != feedbackBufferMaxMinutes {
		t.Fatalf("flush records = %d, want %d", len(records), feedbackBufferMaxMinutes)
	}

	// A new minute past the bound prunes again and counts what it drops.
	*clock += 60
	if result := store.ProcessFeedback("source1", "192.0.2.10:8080", 4, nil, "", ""); result.Outcome != FeedbackAccepted {
		t.Fatalf("outcome = %v, want accepted", result.Outcome)
	}
	dropped, droppedSuccess, droppedFailure = store.BufferDropped()
	if dropped != 2 || droppedSuccess != 2 || droppedFailure != 0 {
		t.Fatalf("dropped = %d (%d success, %d failure), want 2 (2 success, 0 failure)",
			dropped, droppedSuccess, droppedFailure)
	}
}
