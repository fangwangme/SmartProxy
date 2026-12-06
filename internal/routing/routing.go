// Package routing turns a view of the visible proxy set into per-source
// candidate pools. It is a pure algorithm: it holds no state and performs no
// I/O.
package routing

import (
	"math"
	"math/rand"
	"sort"
	"strings"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// isSocks reports whether the canonical proxy URL uses a SOCKS protocol.
func isSocks(proxy string) bool {
	return strings.HasPrefix(proxy, "socks4://") || strings.HasPrefix(proxy, "socks5://")
}

// TopTier is the reporting tier list; it is also the input to
// selection_strategy = tiered.
func TopTier(stats map[string]*domain.ProxyStat, active map[string]struct{}, baseline float64, maxPoolSize, topTierSize int, allowSocks bool) map[string]struct{} {
	type entry struct {
		proxy string
		score float64
	}
	entries := make([]entry, 0, len(active))
	for proxy := range active {
		if !allowSocks && isSocks(proxy) {
			continue
		}
		score := baseline
		if stat := stats[proxy]; stat != nil {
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
	if len(entries) > maxPoolSize {
		entries = entries[:maxPoolSize]
	}
	topTier := map[string]struct{}{}
	for index, entry := range entries {
		if index >= topTierSize {
			break
		}
		topTier[entry.proxy] = struct{}{}
	}
	return topTier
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
	shape domain.Shape,
) domain.CandidateDraw {
	position := make(map[string]int, len(active)+len(reserve))
	allowSocks := shape.AllowsSocks(source)
	for proxy := range active {
		if !allowSocks && isSocks(proxy) {
			continue
		}
		position[proxy] = 0
	}
	for index, proxy := range reserve {
		if !allowSocks && isSocks(proxy) {
			continue
		}
		if _, exists := position[proxy]; !exists {
			position[proxy] = index + 1
		}
	}
	type candidate struct {
		proxy     string
		score     float64
		position  int
		lastTried float64
	}
	entries := make([]candidate, 0, len(position))
	for proxy, pos := range position {
		entry := candidate{proxy: proxy, score: baseline, position: pos}
		if stat := stats[proxy]; stat != nil {
			entry.score = stat.Score
			if stat.LastHandedOutTS != nil && *stat.LastHandedOutTS > entry.lastTried {
				entry.lastTried = *stat.LastHandedOutTS
			}
			if stat.LastFeedbackTS != nil && *stat.LastFeedbackTS > entry.lastTried {
				entry.lastTried = *stat.LastFeedbackTS
			}
		}
		entries = append(entries, entry)
	}
	// Precompute every sort key; the comparator must not do map lookups.
	sort.Slice(entries, func(i, j int) bool {
		left, right := entries[i], entries[j]
		if left.score != right.score {
			return left.score > right.score
		}
		if left.position != right.position {
			return left.position < right.position
		}
		if left.lastTried != right.lastTried {
			return left.lastTried < right.lastTried
		}
		return left.proxy < right.proxy
	})

	visible := len(entries)
	poolSize := shape.PoolSize(source)
	explorationSlots := shape.Exploration(source)
	capacity := visible
	if poolSize < capacity {
		capacity = poolSize
	}
	exploration := explorationCount(visible, capacity, poolSize, explorationSlots)

	ranked := make([]string, 0, capacity-exploration)
	for _, entry := range entries[:capacity-exploration] {
		ranked = append(ranked, entry.proxy)
	}
	rest := append([]candidate(nil), entries[capacity-exploration:]...)
	sort.SliceStable(rest, func(i, j int) bool {
		left, right := rest[i], rest[j]
		leftOutside, rightOutside := left.position > 0, right.position > 0
		if leftOutside != rightOutside {
			return !leftOutside
		}
		if left.lastTried != right.lastTried {
			return left.lastTried < right.lastTried
		}
		if left.position != right.position {
			return left.position < right.position
		}
		return left.proxy < right.proxy
	})
	exploring := make([]string, 0, exploration)
	for _, entry := range rest[:exploration] {
		exploring = append(exploring, entry.proxy)
	}

	pool := make([]string, 0, len(ranked)+len(exploring))
	pool = append(pool, ranked...)
	pool = append(pool, exploring...)
	share := 0.0
	if capacity > 0 {
		share = float64(exploration) / float64(capacity)
	}
	topScore := 0.0
	if len(pool) > 0 {
		if stat := stats[pool[0]]; stat != nil {
			topScore = stat.Score
		} else {
			topScore = baseline
		}
	}
	return domain.CandidateDraw{
		Pool:             pool,
		Ranked:           ranked,
		Exploring:        exploring,
		CumWeights:       cumulativeWeights(source, ranked, stats, topTier, baseline, shape),
		ExplorationShare: share,
		TopScore:         topScore,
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
	shape domain.Shape,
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
func BuildPremiumList(stats map[string]map[string]*domain.ProxyStat, active map[string]struct{}, minUsage int64, baseline float64, limit int, shape domain.Shape) []domain.PremiumEntry {
	best := map[string]domain.PremiumEntry{}
	for source, sourceStats := range stats {
		for proxy, stat := range sourceStats {
			if _, ok := active[proxy]; !ok {
				continue
			}
			if isSocks(proxy) && !shape.AllowsSocks(source) {
				continue
			}
			if !domain.PremiumGrade(stat, minUsage, baseline) {
				continue
			}
			current, ok := best[proxy]
			if !ok || stat.Score > current.Score || (stat.Score == current.Score && source < current.Source) {
				best[proxy] = domain.PremiumEntry{Proxy: proxy, Source: source, Score: stat.Score}
			}
		}
	}
	entries := make([]domain.PremiumEntry, 0, len(best))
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

// Draw picks one member of a pool: uniform over exploration slots, otherwise
// from the ranked slots by their cumulative weights.
func Draw(draw domain.CandidateDraw, rng *rand.Rand) string {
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
