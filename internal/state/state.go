// Package state holds all reputation state - stats, leases, outage guards and
// the premium list - behind one lock and publishes routing snapshots.
package state

import (
	"log/slog"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/scoring"
)

// OutageParams are the outage guard thresholds.
type OutageParams struct {
	Enabled       bool
	WindowSize    int
	WindowMaxSize int
	MinDistinct   int
	FalsePositive float64
	BaselineAlpha float64
	HealthyRatio  float64
	FailureRatio  float64
	RecoveryRatio float64
}

// Params is the complete policy the store runs on.
type Params struct {
	Scoring           scoring.Params
	Shape             routing.Shape
	Baseline          float64
	PremiumMinUsage   int64
	PremiumPoolSize   int
	TopTierSize       int
	MaxPoolSize       int
	StatsMultiplier   int
	InflightTimeout   time.Duration
	Outage            OutageParams
	DedupTTL          time.Duration
	DedupCap          int
	PredefinedSources []string
	DefaultSource     string
}

// Handout is one served proxy.
type Handout struct {
	Proxy     string
	Source    string
	HandoutID string
}

// Stats is one snapshot of the counters the API exposes.
type Stats struct {
	AcceptedSuccess  int64
	AcceptedFailure  int64
	AcceptedUnscored int64
	Unmatched        int64
	Duplicate        int64
	Mismatch         int64
	DedupEvictions   int64
	Active           int
	Reserve          int
	Premium          int
	IsValidating     bool
	Guards           map[string]GuardStatus
}

// GuardStatus is the exported state of one source's outage guard.
type GuardStatus struct {
	Active        bool
	PausedUpdates int64
}

// SourceSyncInfo is one source's post-sync shape, for the log line.
type SourceSyncInfo struct {
	Source    string
	Visible   int
	Ranked    int
	Exploring int
	TopScore  float64
}

type guard struct {
	active                bool
	previousWindowHealthy bool
	observations          []observation
	journal               map[statKey]statSnapshot
	removedPremium        []routing.PremiumEntry
	pausedUpdates         int64
	completedWindows      int64
	lastTransition        *float64
	baseline              *float64
}

type observation struct {
	proxy   string
	success bool
}

type statKey struct {
	source string
	proxy  string
}

type statSnapshot struct {
	score            float64
	qualitySlow      float64
	qualityFast      float64
	qualityUpdatedTS *float64
	successCount     int64
	failureCount     int64
	avgLatencyMS     *float64
	lastFeedbackTS   *float64
	recentResults    []domain.Result
}

// Store is the single reputation store.
type Store struct {
	mu    sync.Mutex
	p     Params
	rngMu sync.Mutex
	rng   *rand.Rand

	logger *slog.Logger

	stats          map[string]map[string]*domain.ProxyStat
	active         map[string]struct{}
	reserve        []string
	guards         map[string]*guard
	premium        []routing.PremiumEntry
	premiumByProxy map[string]string

	leases    map[string]*domain.Lease
	dedup     map[string]float64
	dedupRing []string

	snapshot     atomic.Pointer[routing.Snapshot]
	generation   uint64
	pendingPools map[string]routing.CandidateDraw
	clock        func() float64

	acceptedSuccess  int64
	acceptedFailure  int64
	acceptedUnscored int64
	unmatched        int64
	duplicate        int64
	mismatch         int64
	dedupEvictions   int64
	warnedUnscored   map[[2]string]struct{}

	validationTargetFailures map[[2]string]int64

	minuteBuffer map[int64]map[string]*minuteCounts
	flushPending *flushPending

	lastFlushSuccess        *float64
	lastValidationSuccess   *float64
	lastValidationHealthy   bool
	isValidating            bool
	lastBackupDuration      float64
	lastLockHold            float64
	lastPlanRefreshDuration float64
}

type minuteCounts struct {
	success int64
	failure int64
}

type flushPending struct {
	id      string
	records []MinuteRecord
}

// New builds an empty store. Stats for predefined sources are created lazily.
func New(p Params, logger *slog.Logger) *Store {
	store := &Store{
		p:                        p,
		logger:                   logger,
		rng:                      rand.New(rand.NewSource(time.Now().UnixNano())),
		stats:                    map[string]map[string]*domain.ProxyStat{},
		active:                   map[string]struct{}{},
		guards:                   map[string]*guard{},
		premiumByProxy:           map[string]string{},
		leases:                   map[string]*domain.Lease{},
		dedup:                    map[string]float64{},
		warnedUnscored:           map[[2]string]struct{}{},
		validationTargetFailures: map[[2]string]int64{},
		minuteBuffer:             map[int64]map[string]*minuteCounts{},
		pendingPools:             map[string]routing.CandidateDraw{},
		clock:                    nowSeconds,
	}
	for _, source := range p.PredefinedSources {
		store.stats[source] = map[string]*domain.ProxyStat{}
	}
	store.publishLocked()
	return store
}

// Params returns the current policy.
func (s *Store) Params() Params {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.p
}

func (s *Store) statsPool(source string) map[string]*domain.ProxyStat {
	pool, ok := s.stats[source]
	if !ok {
		pool = map[string]*domain.ProxyStat{}
		s.stats[source] = pool
	}
	return pool
}

func (s *Store) shape() routing.Shape {
	return s.p.Shape
}

// NormalizeSource maps an unknown source to the configured default.
func (s *Store) NormalizeSource(source string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, known := range s.p.PredefinedSources {
		if known == source {
			return source
		}
	}
	return s.p.DefaultSource
}

// ApplySync publishes a database view: the live set and the reserve, then ages
// every stat, sweeps leases, seeds pool members, truncates dead history and
// rebuilds every pool.
func (s *Store) ApplySync(active map[string]struct{}, reserve []string, now float64) []SourceSyncInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = active
	s.reserve = append([]string(nil), reserve...)
	infos := s.rebuildAllLocked(now, true)
	s.publishLocked()
	return infos
}

// PublishReserve republishes rows a fetch just committed without touching the
// live set.
func (s *Store) PublishReserve(reserve []string, now float64) []SourceSyncInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserve = append([]string(nil), reserve...)
	infos := s.rebuildAllLocked(now, false)
	s.publishLocked()
	return infos
}

// RefreshPools rebuilds every pool from the current in-memory state.
func (s *Store) RefreshPools(now float64) {
	started := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rebuildAllLocked(now, false)
	s.publishLocked()
	s.lastPlanRefreshDuration = time.Since(started).Seconds()
}

func (s *Store) rebuildAllLocked(now float64, age bool) []SourceSyncInfo {
	infos := make([]SourceSyncInfo, 0, len(s.p.PredefinedSources))
	for _, source := range s.p.PredefinedSources {
		pool := s.statsPool(source)
		for proxy := range s.active {
			if _, exists := pool[proxy]; !exists {
				stat := scoring.NewStat(s.p.Scoring)
				pool[proxy] = &stat
			}
		}
		if age {
			for _, stat := range pool {
				scoring.AgeTo(stat, s.p.Scoring, now)
				s.pruneLeases(stat, now)
			}
			s.truncateLocked(source, pool)
		}
		topTier := s.topTierLocked(pool)
		draw := routing.BuildPool(source, pool, s.active, s.reserve, topTier, s.p.Baseline, s.shape(), now)
		for _, proxy := range draw.Pool {
			if _, exists := pool[proxy]; !exists {
				stat := scoring.NewStat(s.p.Scoring)
				pool[proxy] = &stat
			}
		}
		topScore := 0.0
		if len(draw.Pool) > 0 {
			if stat := pool[draw.Pool[0]]; stat != nil {
				topScore = stat.Score
			}
		}
		infos = append(infos, SourceSyncInfo{
			Source:    source,
			Visible:   len(s.active) + len(s.reserve),
			Ranked:    len(draw.Ranked),
			Exploring: len(draw.Exploring),
			TopScore:  topScore,
		})
		s.setPoolLocked(source, draw)
	}
	s.syncPremiumLocked()
	return infos
}

// poolCache keeps the freshly built draw until publication replaces the
// snapshot; it only exists so rebuildAllLocked can gather log info.
func (s *Store) setPoolLocked(source string, draw routing.CandidateDraw) {
	if s.pendingPools == nil {
		s.pendingPools = map[string]routing.CandidateDraw{}
	}
	s.pendingPools[source] = draw
}

// topTierLocked is the reporting tier list; it is also the input to
// selection_strategy = tiered.
func (s *Store) topTierLocked(pool map[string]*domain.ProxyStat) map[string]struct{} {
	type entry struct {
		proxy string
		score float64
	}
	entries := make([]entry, 0, len(s.active))
	for proxy := range s.active {
		score := s.p.Baseline
		if stat := pool[proxy]; stat != nil {
			score = stat.Score
		}
		entries = append(entries, entry{proxy: proxy, score: score})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].score != entries[j].score {
			return entries[i].score > entries[j].score
		}
		return entries[i].proxy < entries[j].proxy
	})
	if len(entries) > s.p.MaxPoolSize {
		entries = entries[:s.p.MaxPoolSize]
	}
	topTier := map[string]struct{}{}
	for index, entry := range entries {
		if index >= s.p.TopTierSize {
			break
		}
		topTier[entry.proxy] = struct{}{}
	}
	return topTier
}

func (s *Store) truncateLocked(source string, pool map[string]*domain.ProxyStat) {
	maxSize := s.p.MaxPoolSize * s.p.StatsMultiplier
	if len(pool) <= maxSize {
		return
	}
	servable := make(map[string]struct{}, len(s.active)+len(s.reserve))
	for proxy := range s.active {
		servable[proxy] = struct{}{}
	}
	for _, proxy := range s.reserve {
		servable[proxy] = struct{}{}
	}
	live := make([]string, 0, len(pool))
	dead := make([]string, 0, len(pool))
	for proxy := range pool {
		if _, ok := servable[proxy]; ok {
			live = append(live, proxy)
		} else {
			dead = append(dead, proxy)
		}
	}
	room := maxSize - len(live)
	if room <= 0 {
		s.logger.Warn("stats pool at or above limit; dropping all dead history",
			"source", source, "live", len(live), "dead", len(dead), "limit", maxSize)
		for _, proxy := range dead {
			delete(pool, proxy)
		}
		return
	}
	sort.Slice(dead, func(i, j int) bool {
		left, right := pool[dead[i]], pool[dead[j]]
		leftTS, rightTS := feedbackTS(left), feedbackTS(right)
		if leftTS != rightTS {
			return leftTS > rightTS
		}
		return left.Score > right.Score
	})
	evicted := len(dead) - room
	for _, proxy := range dead[room:] {
		delete(pool, proxy)
	}
	s.logger.Info("stats pool truncated",
		"source", source, "total", len(pool)+evicted, "evicted", evicted, "live", len(live), "limit", maxSize)
}

func feedbackTS(stat *domain.ProxyStat) float64 {
	if stat.LastFeedbackTS == nil {
		return 0
	}
	return *stat.LastFeedbackTS
}

func (s *Store) publishLocked() {
	if s.pendingPools == nil {
		s.pendingPools = map[string]routing.CandidateDraw{}
	}
	pools := make(map[string]routing.CandidateDraw, len(s.pendingPools))
	for source, draw := range s.pendingPools {
		pools[source] = draw
	}
	active := make(map[string]struct{}, len(s.active))
	for proxy := range s.active {
		active[proxy] = struct{}{}
	}
	s.generation++
	snapshot := &routing.Snapshot{
		Generation: s.generation,
		Pools:      pools,
		Premium:    append([]routing.PremiumEntry(nil), s.premium...),
		Active:     active,
		Reserve:    append([]string(nil), s.reserve...),
	}
	s.snapshot.Store(snapshot)
}

func (s *Store) syncPremiumLocked() {
	s.premium = routing.BuildPremiumList(s.stats, s.active, s.p.PremiumMinUsage, s.p.Baseline, s.p.PremiumPoolSize)
	s.premiumByProxy = make(map[string]string, len(s.premium))
	for _, entry := range s.premium {
		s.premiumByProxy[entry.Proxy] = entry.Source
	}
}

// Handout draws one proxy for a source and records its lease. It returns nil
// only when the source's pool is empty, which means the database holds no
// proxy.
func (s *Store) Handout(source string) *Handout {
	source = s.NormalizeSource(source)
	snapshot := s.snapshot.Load()
	draw, ok := snapshot.Pools[source]
	if !ok {
		s.mu.Lock()
		s.rebuildAllLocked(s.clock(), false)
		s.publishLocked()
		s.mu.Unlock()
		snapshot = s.snapshot.Load()
		draw, ok = snapshot.Pools[source]
	}
	if !ok || len(draw.Pool) == 0 {
		return nil
	}
	s.rngMu.Lock()
	proxy := drawPick(draw, s.rng)
	s.rngMu.Unlock()
	if proxy == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stat := s.statsPool(source)[proxy]
	if stat == nil {
		value := scoring.NewStat(s.p.Scoring)
		stat = &value
		s.statsPool(source)[proxy] = stat
	}
	id := s.markHandedOutLocked(source, proxy, stat, s.clock())
	s.logger.Debug("handout", "source", source, "proxy", proxy, "handout_id", id)
	return &Handout{Proxy: proxy, Source: source, HandoutID: id}
}

func drawPick(draw routing.CandidateDraw, rng *rand.Rand) string {
	if len(draw.Exploring) > 0 && (len(draw.Ranked) == 0 || rng.Float64() < draw.ExplorationShare) {
		return draw.Exploring[rng.Intn(len(draw.Exploring))]
	}
	if len(draw.Ranked) == 0 {
		return ""
	}
	if draw.CumWeights == nil {
		return draw.Ranked[rng.Intn(len(draw.Ranked))]
	}
	total := draw.CumWeights[len(draw.CumWeights)-1]
	target := rng.Float64() * total
	index := sort.SearchFloat64s(draw.CumWeights, target)
	if index >= len(draw.Ranked) {
		index = len(draw.Ranked) - 1
	}
	return draw.Ranked[index]
}

// PremiumHandout draws uniformly from the served premium list.
func (s *Store) PremiumHandout() *Handout {
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var candidates []routing.PremiumEntry
	for _, entry := range s.premium {
		stat := s.statsPool(entry.Source)[entry.Proxy]
		if stat == nil {
			continue
		}
		if _, active := s.active[entry.Proxy]; !active {
			continue
		}
		if !routing.PremiumGrade(stat, s.p.PremiumMinUsage, s.p.Baseline) {
			continue
		}
		candidates = append(candidates, entry)
	}
	if len(candidates) == 0 {
		s.syncPremiumLocked()
		for _, entry := range s.premium {
			if _, active := s.active[entry.Proxy]; !active {
				continue
			}
			if stat := s.statsPool(entry.Source)[entry.Proxy]; stat != nil {
				candidates = append(candidates, entry)
			}
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	s.rngMu.Lock()
	choice := candidates[s.rng.Intn(len(candidates))]
	s.rngMu.Unlock()
	stat := s.statsPool(choice.Source)[choice.Proxy]
	if stat == nil {
		return nil
	}
	id := s.markHandedOutLocked(choice.Source, choice.Proxy, stat, now)
	return &Handout{Proxy: choice.Proxy, Source: choice.Source, HandoutID: id}
}

// ApplyActiveDelta applies a committed validation chunk to the in-memory live
// set and republishes the pools.
func (s *Store) ApplyActiveDelta(successes, failures []string, now float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	successSet := make(map[string]struct{}, len(successes))
	for _, proxy := range successes {
		s.active[proxy] = struct{}{}
		successSet[proxy] = struct{}{}
	}
	for _, proxy := range failures {
		delete(s.active, proxy)
	}
	if len(successSet) > 0 {
		reserve := s.reserve[:0]
		for _, proxy := range s.reserve {
			if _, ok := successSet[proxy]; !ok {
				reserve = append(reserve, proxy)
			}
		}
		s.reserve = reserve
	}
	s.rebuildAllLocked(now, false)
	s.publishLocked()
}

func (s *Store) markHandedOutLocked(source, proxy string, stat *domain.ProxyStat, now float64) string {
	stat.HandoutCount++
	stat.LastHandedOutTS = &now
	s.pruneLeases(stat, now)
	id := uuid.NewString()
	lease := &domain.Lease{ID: id, Source: source, Proxy: proxy, Expires: now + s.p.InflightTimeout.Seconds()}
	stat.Leases = append(stat.Leases, lease)
	s.leases[id] = lease
	return id
}

func nowSeconds() float64 {
	return float64(time.Now().UnixNano()) / float64(time.Second)
}

// SetClock replaces the store's clock. Tests use it for lease and decay
// determinism; production leaves the wall clock in place.
func (s *Store) SetClock(clock func() float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = clock
}

// BestRecordsOutside returns, per source, the best-scored feedback records
// outside covered with the current policy.
func (s *Store) BestRecordsOutside(covered map[string]struct{}) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bestRecordsOutsideLocked(s.p.Shape, covered)
}

// BestRecordsOutsideWith derives retained records under a candidate policy
// without publishing it, so a reload can query the database before its swap.
func (s *Store) BestRecordsOutsideWith(p Params, covered map[string]struct{}) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bestRecordsOutsideLocked(p.Shape, covered)
}

func (s *Store) bestRecordsOutsideLocked(shape routing.Shape, covered map[string]struct{}) []string {
	seen := map[string]struct{}{}
	var wanted []string
	for source, pool := range s.stats {
		limit := shape.PoolSize(source)
		type candidate struct {
			proxy string
			score float64
		}
		candidates := make([]candidate, 0, limit)
		for proxy, stat := range pool {
			if _, ok := covered[proxy]; ok || stat.LastFeedbackTS == nil {
				continue
			}
			candidates = append(candidates, candidate{proxy: proxy, score: stat.Score})
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].score != candidates[j].score {
				return candidates[i].score > candidates[j].score
			}
			return candidates[i].proxy < candidates[j].proxy
		})
		if len(candidates) > limit {
			candidates = candidates[:limit]
		}
		for _, item := range candidates {
			if _, ok := seen[item.proxy]; ok {
				continue
			}
			seen[item.proxy] = struct{}{}
			wanted = append(wanted, item.proxy)
		}
	}
	return wanted
}

// ApplyReload publishes a validated reload in one swap: configuration,
// sources, reserve, pools and premium.
func (s *Store) ApplyReload(p Params, reserve []string, now float64) []SourceSyncInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p = p
	keep := make(map[string]struct{}, len(p.PredefinedSources))
	for _, source := range p.PredefinedSources {
		keep[source] = struct{}{}
		if _, exists := s.stats[source]; !exists {
			s.stats[source] = map[string]*domain.ProxyStat{}
		}
	}
	for source := range s.stats {
		if _, ok := keep[source]; ok {
			continue
		}
		delete(s.stats, source)
		delete(s.guards, source)
		delete(s.pendingPools, source)
	}
	s.reserve = append([]string(nil), reserve...)
	infos := s.rebuildAllLocked(now, false)
	s.publishLocked()
	return infos
}
