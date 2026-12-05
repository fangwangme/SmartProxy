// Package routing turns the visible proxy set into per-source candidate pools
// and the immutable snapshot a handout reads.
package routing

import (
	"math"
	"sort"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Override is one source's pool-shape override. Nil fields inherit the
// [source_pool] value.
type Override struct {
	CandidatePoolSize  *int
	ExplorationSlots   *int
	SoftmaxTemperature *float64
}

// Shape resolves the effective pool shape for a source.
type Shape struct {
	CandidatePoolSize     int
	ExplorationSlots      int
	SoftmaxTemperature    float64
	SelectionStrategy     string
	SelectionWeightFloor  float64
	TopTierLoadPercentage int
	Overrides             map[string]Override
}

// PoolSize is the source's effective candidate_pool_size.
func (s Shape) PoolSize(source string) int {
	if override, ok := s.Overrides[source]; ok && override.CandidatePoolSize != nil {
		return *override.CandidatePoolSize
	}
	return s.CandidatePoolSize
}

// Exploration is the source's effective exploration_slots.
func (s Shape) Exploration(source string) int {
	if override, ok := s.Overrides[source]; ok && override.ExplorationSlots != nil {
		return *override.ExplorationSlots
	}
	return s.ExplorationSlots
}

// Temperature is the source's effective softmax_temperature.
func (s Shape) Temperature(source string) float64 {
	if override, ok := s.Overrides[source]; ok && override.SoftmaxTemperature != nil {
		return *override.SoftmaxTemperature
	}
	return s.SoftmaxTemperature
}

// CandidateDraw is one source's pool and the two ways a handout picks from it.
type CandidateDraw struct {
	Pool             []string
	Ranked           []string
	Exploring        []string
	CumWeights       []float64
	ExplorationShare float64
}

// PremiumEntry is one member of the served premium list.
type PremiumEntry struct {
	Proxy  string
	Source string
	Score  float64
}

// Snapshot is the immutable routing state published through an atomic pointer.
type Snapshot struct {
	Generation uint64
	Pools      map[string]CandidateDraw
	Premium    []PremiumEntry
	Active     map[string]struct{}
	Reserve    []string
}

// BuildPool refills one source's candidate pool. stats and active are read,
// never mutated.
func BuildPool(
	source string,
	stats map[string]*domain.ProxyStat,
	active map[string]struct{},
	reserve []string,
	topTier map[string]struct{},
	baseline float64,
	shape Shape,
	now float64,
) CandidateDraw {
	position := make(map[string]int, len(active)+len(reserve))
	for proxy := range active {
		position[proxy] = 0
	}
	for index, proxy := range reserve {
		if _, exists := position[proxy]; !exists {
			position[proxy] = index + 1
		}
	}
	candidates := make([]string, 0, len(position))
	for proxy := range position {
		candidates = append(candidates, proxy)
	}

	lastTried := func(proxy string) float64 {
		stat := stats[proxy]
		if stat == nil {
			return 0
		}
		value := 0.0
		if stat.LastHandedOutTS != nil && *stat.LastHandedOutTS > value {
			value = *stat.LastHandedOutTS
		}
		if stat.LastFeedbackTS != nil && *stat.LastFeedbackTS > value {
			value = *stat.LastFeedbackTS
		}
		return value
	}
	scoreOf := func(proxy string) float64 {
		if stat := stats[proxy]; stat != nil {
			return stat.Score
		}
		return baseline
	}

	sort.Slice(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		leftScore, rightScore := scoreOf(left), scoreOf(right)
		if leftScore != rightScore {
			return leftScore > rightScore
		}
		if position[left] != position[right] {
			return position[left] < position[right]
		}
		if leftTried, rightTried := lastTried(left), lastTried(right); leftTried != rightTried {
			return leftTried < rightTried
		}
		return left < right
	})

	visible := len(candidates)
	poolSize := shape.PoolSize(source)
	explorationSlots := shape.Exploration(source)
	capacity := visible
	if poolSize < capacity {
		capacity = poolSize
	}
	exploration := explorationCount(visible, capacity, poolSize, explorationSlots)

	ranked := append([]string(nil), candidates[:capacity-exploration]...)
	rest := append([]string(nil), candidates[capacity-exploration:]...)
	sort.SliceStable(rest, func(i, j int) bool {
		left, right := rest[i], rest[j]
		leftOutside, rightOutside := position[left] > 0, position[right] > 0
		if leftOutside != rightOutside {
			return !leftOutside
		}
		if leftTried, rightTried := lastTried(left), lastTried(right); leftTried != rightTried {
			return leftTried < rightTried
		}
		if position[left] != position[right] {
			return position[left] < position[right]
		}
		return left < right
	})
	exploring := rest[:exploration]

	pool := make([]string, 0, len(ranked)+len(exploring))
	pool = append(pool, ranked...)
	pool = append(pool, exploring...)
	share := 0.0
	if capacity > 0 {
		share = float64(exploration) / float64(capacity)
	}
	return CandidateDraw{
		Pool:             pool,
		Ranked:           ranked,
		Exploring:        exploring,
		CumWeights:       cumulativeWeights(source, ranked, stats, topTier, baseline, shape),
		ExplorationShare: share,
	}
}

// explorationCount implements the small-pool table of the scoring spec 4.2.
func explorationCount(visible, capacity, poolSize, explorationSlots int) int {
	if explorationSlots == 0 || capacity == 0 {
		return 0
	}
	if explorationSlots >= poolSize {
		return capacity
	}
	if visible <= poolSize {
		count := int(math.Round(float64(capacity) * float64(explorationSlots) / float64(poolSize)))
		if capacity >= 2 && count < 1 {
			count = 1
		}
		if count > capacity-1 {
			count = capacity - 1
		}
		return count
	}
	return explorationSlots
}

func cumulativeWeights(
	source string,
	candidates []string,
	stats map[string]*domain.ProxyStat,
	topTier map[string]struct{},
	baseline float64,
	shape Shape,
) []float64 {
	if len(candidates) == 0 || shape.SelectionStrategy == "uniform" {
		return nil
	}
	scores := make([]float64, len(candidates))
	for index, proxy := range candidates {
		if stat := stats[proxy]; stat != nil {
			scores[index] = stat.Score
		} else {
			scores[index] = baseline
		}
	}
	var weights []float64
	switch shape.SelectionStrategy {
	case "softmax":
		top := scores[0]
		for _, score := range scores[1:] {
			if score > top {
				top = score
			}
		}
		temperature := shape.Temperature(source)
		weights = make([]float64, len(scores))
		for index, score := range scores {
			weights[index] = math.Exp((score - top) / temperature)
		}
	case "tiered":
		inTop := 0
		for _, proxy := range candidates {
			if _, ok := topTier[proxy]; ok {
				inTop++
			}
		}
		if inTop == 0 || inTop == len(candidates) {
			weights = make([]float64, len(candidates))
			for index := range weights {
				weights[index] = 1
			}
		} else {
			share := float64(shape.TopTierLoadPercentage) / 100
			topWeight := share / float64(inTop)
			bottomWeight := (1 - share) / float64(len(candidates)-inTop)
			weights = make([]float64, len(candidates))
			for index, proxy := range candidates {
				if _, ok := topTier[proxy]; ok {
					weights[index] = topWeight
				} else {
					weights[index] = bottomWeight
				}
			}
		}
	default: // weighted
		weights = make([]float64, len(scores))
		for index, score := range scores {
			weights[index] = math.Max(shape.SelectionWeightFloor, score)
		}
	}
	cumulative := make([]float64, len(weights))
	running := 0.0
	for index, weight := range weights {
		running += weight
		cumulative[index] = running
	}
	if running <= 0 {
		return nil
	}
	return cumulative
}

// BuildPremiumList returns the active, premium-grade proxies in the order the
// endpoint serves them: highest score first, URL as the tie-break.
func BuildPremiumList(stats map[string]map[string]*domain.ProxyStat, active map[string]struct{}, minUsage int64, baseline float64, limit int) []PremiumEntry {
	best := map[string]PremiumEntry{}
	for source, sourceStats := range stats {
		for proxy, stat := range sourceStats {
			if _, ok := active[proxy]; !ok {
				continue
			}
			if !PremiumGrade(stat, minUsage, baseline) {
				continue
			}
			if current, ok := best[proxy]; !ok || stat.Score > current.Score {
				best[proxy] = PremiumEntry{Proxy: proxy, Source: source, Score: stat.Score}
			}
		}
	}
	entries := make([]PremiumEntry, 0, len(best))
	for _, entry := range best {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Score != entries[j].Score {
			return entries[i].Score > entries[j].Score
		}
		return entries[i].Proxy < entries[j].Proxy
	})
	if limit < 0 {
		limit = 0
	}
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries
}

// PremiumGrade is the explicit quality contract of /get-premium-proxy.
func PremiumGrade(stat *domain.ProxyStat, minUsage int64, baseline float64) bool {
	usage := stat.SuccessCount + stat.FailureCount
	if usage < minUsage {
		return false
	}
	return stat.Score > baseline
}
