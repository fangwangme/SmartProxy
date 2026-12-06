// Package state holds the reputation state - stats, leases, outage guards,
// the premium list and the snapshot pointer - behind one lock. It performs no
// I/O and knows nothing about routing algorithms; the app supplies a builder
// that turns the view into an immutable snapshot and the draw function that
// picks one candidate.
package state

import (
	"context"
	"log/slog"
	"math/rand"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/fangwangme/SmartProxy/internal/domain"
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
	Shape             domain.Shape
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
type Handout = domain.Handout

// GuardStatus is the exported state of one source's outage guard.
type GuardStatus = domain.GuardStatus

// View is the read-only state handed to a snapshot builder under the lock.
// The builder must not retain the pointers after it returns.
type View struct {
	Stats   map[string]map[string]*domain.ProxyStat
	Active  map[string]struct{}
	Reserve []string
	Params  Params
	Now     float64
}

// Builder turns a View into the immutable snapshot that handouts read.
type Builder func(View) domain.Snapshot

// DrawFunc picks one member of a candidate pool. Routing supplies it so this
// package does not depend on the routing algorithms.
type DrawFunc func(domain.CandidateDraw, *rand.Rand) string

type guard struct {
	active                bool
	previousWindowHealthy bool
	observations          []observation
	journal               map[statKey]statSnapshot
	removedPremium        []domain.PremiumEntry
	pausedUpdates         int64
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
	mu sync.Mutex
	p  Params

	sources atomic.Pointer[sourceIndex]

	randPool    sync.Pool
	seedCounter atomic.Int64

	builder Builder
	draw    DrawFunc
	logger  *slog.Logger
	debug   bool

	stats          map[string]map[string]*domain.ProxyStat
	active         map[string]struct{}
	reserve        []string
	guards         map[string]*guard
	premium        []domain.PremiumEntry
	premiumByProxy map[string]string

	leases     map[string]*domain.Lease
	dedup      map[string]float64
	dedupRing  []string
	dedupHead  int
	dedupCount int

	snapshot atomic.Pointer[domain.Snapshot]
	clock    func() float64

	premiumDirty   bool
	premiumChecked time.Time

	acceptedSuccess  int64
	acceptedFailure  int64
	acceptedUnscored int64
	unmatched        int64
	duplicate        int64
	mismatch         int64
	dedupEvictions   int64
	warnedUnscored   map[[2]string]struct{}

	minuteBuffer map[int64]map[string]*minuteCounts
	flushPending *flushPending
	// feedbackDropped counts source-minute aggregates discarded because the
	// buffer stayed full through a database outage longer than retention.
	feedbackDropped        int64
	feedbackDroppedSuccess int64
	feedbackDroppedFailure int64
}

// feedbackBufferMaxMinutes bounds the in-memory aggregate queue at seven days
// of minutes. During a longer database outage the oldest minutes are dropped
// (and counted) instead of growing without limit.
const feedbackBufferMaxMinutes = 7 * 24 * 60

type minuteCounts struct {
	success int64
	failure int64
}

type flushPending struct {
	id      string
	records []MinuteRecord
}

type sourceIndex struct {
	known         map[string]struct{}
	defaultSource string
}

func newSourceIndex(p Params) *sourceIndex {
	index := &sourceIndex{
		known:         make(map[string]struct{}, len(p.PredefinedSources)),
		defaultSource: p.DefaultSource,
	}
	for _, source := range p.PredefinedSources {
		index.known[source] = struct{}{}
	}
	return index
}

// New builds an empty store.
func New(p Params, logger *slog.Logger, builder Builder, draw DrawFunc) *Store {
	store := &Store{
		p:              p,
		builder:        builder,
		draw:           draw,
		logger:         logger,
		debug:          logger.Enabled(context.Background(), slog.LevelDebug),
		stats:          map[string]map[string]*domain.ProxyStat{},
		active:         map[string]struct{}{},
		guards:         map[string]*guard{},
		premiumByProxy: map[string]string{},
		leases:         map[string]*domain.Lease{},
		dedup:          map[string]float64{},
		warnedUnscored: map[[2]string]struct{}{},
		minuteBuffer:   map[int64]map[string]*minuteCounts{},
		clock:          nowSeconds,
	}
	store.randPool.New = func() any {
		seed := time.Now().UnixNano() + store.seedCounter.Add(1)
		return rand.New(rand.NewSource(seed))
	}
	for _, source := range p.PredefinedSources {
		store.stats[source] = map[string]*domain.ProxyStat{}
	}
	store.sources.Store(newSourceIndex(p))
	store.rebuildLocked(store.clock(), false)
	return store
}

// SetClock replaces the store's clock. Tests use it for lease and decay
// determinism; production leaves the wall clock in place.
func (s *Store) SetClock(clock func() float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clock = clock
}

func (s *Store) statsPool(source string) map[string]*domain.ProxyStat {
	pool, ok := s.stats[source]
	if !ok {
		pool = map[string]*domain.ProxyStat{}
		s.stats[source] = pool
	}
	return pool
}

// NormalizeSource maps an unknown source to the configured default.
func (s *Store) NormalizeSource(source string) string {
	if index := s.sources.Load(); index != nil {
		if _, ok := index.known[source]; ok {
			return source
		}
		return index.defaultSource
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, known := range s.p.PredefinedSources {
		if known == source {
			return source
		}
	}
	return s.p.DefaultSource
}

// ApplySync publishes a database view: the live set and reserve, then ages
// every stat, sweeps leases, seeds pool members, truncates dead history and
// rebuilds every pool.
func (s *Store) ApplySync(active map[string]struct{}, reserve []string, now float64) domain.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = active
	s.reserve = append([]string(nil), reserve...)
	return s.rebuildLocked(now, true)
}

// PublishReserve republishes rows a fetch just committed without touching the
// live set.
func (s *Store) PublishReserve(reserve []string, now float64) domain.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserve = append([]string(nil), reserve...)
	return s.rebuildLocked(now, false)
}

// RefreshPools rebuilds every pool from the current in-memory state.
func (s *Store) RefreshPools(now float64) domain.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rebuildLocked(now, false)
}

func (s *Store) usableLocked() int {
	usable := len(s.active)
	for _, proxy := range s.reserve {
		if _, ok := s.active[proxy]; !ok {
			usable++
		}
	}
	return usable
}

func (s *Store) rebuildLocked(now float64, age bool) domain.Snapshot {
	for _, source := range s.p.PredefinedSources {
		pool := s.statsPool(source)
		allowSocks := s.p.Shape.AllowsSocks(source)
		for proxy := range s.active {
			if !allowSocks && domain.IsSocks(proxy) {
				continue
			}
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
	}
	view := View{
		Stats:   s.stats,
		Active:  s.active,
		Reserve: s.reserve,
		Params:  s.p,
		Now:     now,
	}
	snapshot := s.builder(view)
	snapshot.UsableProxies = s.usableLocked()
	if snapshot.Pools == nil {
		snapshot.Pools = map[string]domain.CandidateDraw{}
	}
	for source, draw := range snapshot.Pools {
		pool := s.statsPool(source)
		for _, proxy := range draw.Pool {
			if _, exists := pool[proxy]; !exists {
				stat := scoring.NewStat(s.p.Scoring)
				pool[proxy] = &stat
			}
		}
	}
	s.adoptSnapshotLocked(&snapshot)
	return snapshot
}

func (s *Store) adoptSnapshotLocked(snapshot *domain.Snapshot) {
	s.premiumDirty = false
	s.premiumChecked = time.Now()
	s.premium = append([]domain.PremiumEntry(nil), snapshot.Premium...)
	s.premiumByProxy = make(map[string]string, len(s.premium))
	for _, entry := range s.premium {
		s.premiumByProxy[entry.Proxy] = entry.Source
	}
	s.snapshot.Store(snapshot)
}

// publishPremiumLocked republishes the current pools with an updated premium
// list after a feedback demotion.
func (s *Store) publishPremiumLocked() {
	current := s.snapshot.Load()
	if current == nil {
		return
	}
	snapshot := &domain.Snapshot{
		Pools:         current.Pools,
		Premium:       append([]domain.PremiumEntry(nil), s.premium...),
		Active:        current.Active,
		Reserve:       current.Reserve,
		UsableProxies: current.UsableProxies,
	}
	s.snapshot.Store(snapshot)
}

func (s *Store) truncateLocked(source string, pool map[string]*domain.ProxyStat) {
	maxSize := s.p.MaxPoolSize * s.p.StatsMultiplier
	if len(pool) <= maxSize {
		return
	}
	servable := make(map[string]struct{}, len(s.active)+len(s.reserve))
	allowSocks := s.p.Shape.AllowsSocks(source)
	for proxy := range s.active {
		if !allowSocks && domain.IsSocks(proxy) {
			continue
		}
		servable[proxy] = struct{}{}
	}
	for _, proxy := range s.reserve {
		if !allowSocks && domain.IsSocks(proxy) {
			continue
		}
		servable[proxy] = struct{}{}
	}
	live := make([]string, 0, len(pool))
	dead := make([]string, 0, len(pool))
	for proxy, stat := range pool {
		// An outstanding handout is a promise: its report must still find the
		// stat it is about to score. The timeout bounds how long it is kept.
		if _, ok := servable[proxy]; ok || hasOpenLease(stat) {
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

func hasOpenLease(stat *domain.ProxyStat) bool {
	for _, lease := range stat.Leases {
		if !lease.Closed {
			return true
		}
	}
	return false
}

// Handout draws one proxy for a source and records its lease. It returns nil
// when the source's pool is empty: the database holds no proxy the source can
// serve. A source with supports_socks=false can have an empty pool while the
// global active set still holds proxies, so /health's usable count is not a
// per-source signal.
func (s *Store) Handout(source string) *Handout {
	source = s.NormalizeSource(source)
	snapshot := s.snapshot.Load()
	draw, ok := snapshot.Pools[source]
	if !ok {
		s.mu.Lock()
		s.rebuildLocked(s.clock(), false)
		s.mu.Unlock()
		snapshot = s.snapshot.Load()
		draw, ok = snapshot.Pools[source]
	}
	if !ok || len(draw.Pool) == 0 {
		return nil
	}
	rng := s.randPool.Get().(*rand.Rand)
	proxy := s.draw(draw, rng)
	s.randPool.Put(rng)
	if proxy == "" {
		return nil
	}
	id := uuid.NewString()
	s.mu.Lock()
	stat := s.statsPool(source)[proxy]
	if stat == nil {
		value := scoring.NewStat(s.p.Scoring)
		stat = &value
		s.statsPool(source)[proxy] = stat
	}
	s.markHandedOutLocked(source, proxy, id, stat, s.clock())
	s.mu.Unlock()
	// Logging touches the disk; keep it outside the state lock.
	if s.debug {
		s.logger.Debug("handout", "source", source, "proxy", proxy, "handout_id", id)
	}
	return &Handout{Proxy: proxy, Source: source, HandoutID: id}
}

// PremiumHandout draws uniformly from the served premium list.
func (s *Store) PremiumHandout() *Handout {
	now := s.clock()
	id := uuid.NewString()
	s.mu.Lock()
	defer s.mu.Unlock()
	candidates := s.premiumCandidatesLocked()
	if len(candidates) == 0 && s.premiumDirty && time.Since(s.premiumChecked) >= time.Second {
		// A feedback may have created the first premium proxy. Recompute at
		// most once per second instead of rebuilding all pools per request.
		s.premiumChecked = time.Now()
		s.syncPremiumLocked()
		s.premiumDirty = false
		candidates = s.premiumCandidatesLocked()
	}
	if len(candidates) == 0 {
		return nil
	}
	rng := s.randPool.Get().(*rand.Rand)
	choice := candidates[rng.Intn(len(candidates))]
	s.randPool.Put(rng)
	stat := s.statsPool(choice.Source)[choice.Proxy]
	if stat == nil {
		return nil
	}
	s.markHandedOutLocked(choice.Source, choice.Proxy, id, stat, now)
	return &Handout{Proxy: choice.Proxy, Source: choice.Source, HandoutID: id}
}

func (s *Store) premiumCandidatesLocked() []domain.PremiumEntry {
	candidates := make([]domain.PremiumEntry, 0, len(s.premium))
	for _, entry := range s.premium {
		stat := s.statsPool(entry.Source)[entry.Proxy]
		if stat == nil {
			continue
		}
		if _, active := s.active[entry.Proxy]; !active {
			continue
		}
		if !domain.PremiumGrade(stat, s.p.PremiumMinUsage, s.p.Baseline) {
			continue
		}
		candidates = append(candidates, entry)
	}
	return candidates
}

func (s *Store) syncPremiumLocked() {
	if s.builder == nil {
		return
	}
	view := View{
		Stats:   s.stats,
		Active:  s.active,
		Reserve: s.reserve,
		Params:  s.p,
		Now:     s.clock(),
	}
	snapshot := s.builder(view)
	s.premium = append([]domain.PremiumEntry(nil), snapshot.Premium...)
	s.premiumByProxy = make(map[string]string, len(s.premium))
	for _, entry := range s.premium {
		s.premiumByProxy[entry.Proxy] = entry.Source
	}
	s.publishPremiumLocked()
}

// ApplyActiveDelta applies a committed validation chunk to the in-memory live
// set and republishes the pools.
func (s *Store) ApplyActiveDelta(successes, failures []string, now float64) domain.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	successSet := make(map[string]struct{}, len(successes))
	for _, proxy := range successes {
		s.active[proxy] = struct{}{}
		successSet[proxy] = struct{}{}
	}
	reserveSet := make(map[string]struct{}, len(s.reserve)+len(failures))
	for _, proxy := range s.reserve {
		reserveSet[proxy] = struct{}{}
	}
	for _, proxy := range failures {
		delete(s.active, proxy)
		// A failed check is a signal, not an admission test. Keep the row in
		// the servable reserve until the batch-end sync rebuilds it from the
		// database; removing it here would empty the pool mid-batch.
		if _, alreadyReserve := reserveSet[proxy]; !alreadyReserve {
			s.reserve = append(s.reserve, proxy)
			reserveSet[proxy] = struct{}{}
		}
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
	return s.rebuildLocked(now, false)
}

func (s *Store) markHandedOutLocked(source, proxy, id string, stat *domain.ProxyStat, now float64) {
	stat.HandoutCount++
	stat.LastHandedOutTS = &now
	s.pruneLeases(stat, now)
	lease := &domain.Lease{ID: id, Source: source, Proxy: proxy, Expires: now + s.p.InflightTimeout.Seconds()}
	stat.Leases = append(stat.Leases, lease)
	s.leases[id] = lease
}

func nowSeconds() float64 {
	return float64(time.Now().UnixNano()) / float64(time.Second)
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

func (s *Store) bestRecordsOutsideLocked(shape domain.Shape, covered map[string]struct{}) []string {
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
			if !shape.AllowsSocks(source) && domain.IsSocks(proxy) {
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
func (s *Store) ApplyReload(p Params, reserve []string, now float64) domain.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p = p
	s.sources.Store(newSourceIndex(p))
	if !p.Outage.Enabled {
		s.guards = map[string]*guard{}
	}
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
		// The source is gone; its outstanding handout ids can never be
		// reported again. Drop them with the stats instead of leaving the
		// lease map to grow for the life of the process.
		for _, stat := range s.stats[source] {
			for _, lease := range stat.Leases {
				if !lease.Closed {
					delete(s.leases, lease.ID)
				}
			}
		}
		delete(s.stats, source)
		delete(s.guards, source)
	}
	s.reserve = append([]string(nil), reserve...)
	return s.rebuildLocked(now, false)
}

// Snapshot returns the published routing snapshot.
func (s *Store) Snapshot() *domain.Snapshot {
	return s.snapshot.Load()
}
