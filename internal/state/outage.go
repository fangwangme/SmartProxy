package state

import (
	"math"
	"sort"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func (s *Store) guardFor(source string) *guard {
	existing := s.guards[source]
	if existing != nil {
		return existing
	}
	created := &guard{journal: map[statKey]statSnapshot{}}
	s.guards[source] = created
	return created
}

// observeOutageLocked feeds one scored observation to the source's guard and
// reports whether reputation mutations must be paused.
func (s *Store) observeOutageLocked(source, proxy string, success bool, now float64) bool {
	if !s.p.Outage.Enabled {
		return false
	}
	if _, tracked := s.statsPool(source)[proxy]; !tracked {
		return false
	}
	guard := s.guardFor(source)
	guard.observations = append(guard.observations, observation{proxy: proxy, success: success})
	required := s.requiredWindow(guard)
	if len(guard.observations) < required {
		if guard.active {
			guard.pausedUpdates++
		}
		return guard.active
	}

	window := guard.observations[:required]
	distinct := distinctProxies(window)
	successes := 0
	for _, item := range window {
		if item.success {
			successes++
		}
	}
	ratio := float64(successes) / float64(len(window))
	guard.completedWindows++
	enoughProxies := distinct >= s.p.Outage.MinDistinct

	if guard.active {
		guard.pausedUpdates++
		if enoughProxies && guard.baseline != nil && ratio >= *guard.baseline*s.p.Outage.RecoveryRatio {
			guard.active = false
			guard.previousWindowHealthy = true
			guard.lastTransition = &now
			s.logger.Warn("source outage guard recovered",
				"source", source, "success_ratio", ratio, "baseline", *guard.baseline, "distinct_proxies", distinct)
		}
		guard.observations = nil
		guard.journal = map[statKey]statSnapshot{}
		guard.removedPremium = nil
		return true
	}

	reference := ratio
	if guard.baseline != nil {
		reference = *guard.baseline
	}
	broadFailure := guard.previousWindowHealthy &&
		enoughProxies &&
		reference > 0 &&
		ratio <= reference*s.p.Outage.FailureRatio

	guard.observations = nil
	if broadFailure {
		rolledBack := s.rollbackLocked(guard, now)
		s.syncPremiumAfterRollbackLocked(guard)
		guard.active = true
		guard.pausedUpdates += int64(len(window))
		guard.lastTransition = &now
		guard.journal = map[statKey]statSnapshot{}
		guard.removedPremium = nil
		baseline := 0.0
		if guard.baseline != nil {
			baseline = *guard.baseline
		}
		s.logger.Error("source outage guard activated",
			"source", source, "success_ratio", ratio, "baseline", baseline,
			"distinct_proxies", distinct, "window", len(window), "rolled_back", rolledBack)
		s.publishPremiumLocked()
		return true
	}

	if guard.baseline == nil {
		value := ratio
		guard.baseline = &value
	} else {
		value := (1-s.p.Outage.BaselineAlpha)**guard.baseline + s.p.Outage.BaselineAlpha*ratio
		guard.baseline = &value
	}
	guard.previousWindowHealthy = enoughProxies && reference > 0 && ratio >= reference*s.p.Outage.HealthyRatio
	guard.journal = map[statKey]statSnapshot{}
	guard.removedPremium = nil
	return false
}

// requiredWindow implements the false-positive budget: an all-failure run of
// this length must be less likely than the budget under the source's own
// baseline.
func (s *Store) requiredWindow(guard *guard) int {
	if guard.baseline == nil || *guard.baseline <= 0 || *guard.baseline >= 1 {
		return s.p.Outage.WindowSize
	}
	needed := int(math.Ceil(math.Log(s.p.Outage.FalsePositive) / math.Log(1-*guard.baseline)))
	if needed < s.p.Outage.WindowSize {
		return s.p.Outage.WindowSize
	}
	if needed > s.p.Outage.WindowMaxSize {
		return s.p.Outage.WindowMaxSize
	}
	return needed
}

func distinctProxies(window []observation) int {
	seen := map[string]struct{}{}
	for _, item := range window {
		seen[item.proxy] = struct{}{}
	}
	return len(seen)
}

func (s *Store) rollbackLocked(guard *guard, now float64) int {
	keys := make([]statKey, 0, len(guard.journal))
	for key := range guard.journal {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].source != keys[j].source {
			return keys[i].source < keys[j].source
		}
		return keys[i].proxy < keys[j].proxy
	})
	rolledBack := 0
	for _, key := range keys {
		stat := s.statsPool(key.source)[key.proxy]
		if stat == nil {
			continue
		}
		applyStatSnapshot(stat, guard.journal[key])
		rolledBack++
	}
	s.logger.Info("outage rollback applied", "source", keysSource(keys), "stats", rolledBack)
	return rolledBack
}

func keysSource(keys []statKey) string {
	if len(keys) == 0 {
		return ""
	}
	return keys[0].source
}

// syncPremiumAfterRollbackLocked restores the entries demoted during the
// window, but only where the proxy is still active and qualified.
func (s *Store) syncPremiumAfterRollbackLocked(guard *guard) {
	if len(guard.removedPremium) == 0 {
		return
	}
	existing := map[string]struct{}{}
	for _, entry := range s.premium {
		existing[entry.Proxy] = struct{}{}
	}
	changed := false
	for _, entry := range guard.removedPremium {
		if _, present := existing[entry.Proxy]; present {
			continue
		}
		if _, active := s.active[entry.Proxy]; !active {
			continue
		}
		stat := s.statsPool(entry.Source)[entry.Proxy]
		if stat == nil || !domain.PremiumGrade(stat, s.p.PremiumMinUsage, s.p.Baseline) {
			continue
		}
		s.premium = append(s.premium, domain.PremiumEntry{Proxy: entry.Proxy, Source: entry.Source, Score: stat.Score})
		s.premiumByProxy[entry.Proxy] = entry.Source
		existing[entry.Proxy] = struct{}{}
		changed = true
	}
	if !changed {
		return
	}
	sort.Slice(s.premium, func(i, j int) bool {
		if s.premium[i].Score != s.premium[j].Score {
			return s.premium[i].Score > s.premium[j].Score
		}
		return s.premium[i].Proxy < s.premium[j].Proxy
	})
	if len(s.premium) > s.p.PremiumPoolSize {
		s.premium = s.premium[:s.p.PremiumPoolSize]
	}
	s.premiumByProxy = make(map[string]string, len(s.premium))
	for _, entry := range s.premium {
		s.premiumByProxy[entry.Proxy] = entry.Source
	}
}
