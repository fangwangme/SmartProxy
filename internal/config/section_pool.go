package config

import (
	"fmt"
	"math"
	"strings"
	"time"
)

func (c *Config) loadSources(r *reader) error {
	rawSources := r.list("sources", "predefined_sources", "default")
	if len(rawSources) == 0 {
		return fmt.Errorf("[sources] predefined_sources must not be empty")
	}
	seenSources := map[string]bool{}
	for _, source := range rawSources {
		if len(source) > 50 {
			return fmt.Errorf("[sources] source names must be at most 50 characters")
		}
		if seenSources[source] {
			continue
		}
		seenSources[source] = true
		c.Sources.Predefined = append(c.Sources.Predefined, source)
	}
	defaultSource := strings.TrimSpace(r.str("sources", "default_source", "default"))
	if defaultSource == "" || len(defaultSource) > 50 {
		return fmt.Errorf("[sources] default_source must contain 1-50 characters")
	}
	c.Sources.DefaultSource = defaultSource
	found := false
	for _, source := range c.Sources.Predefined {
		if source == defaultSource {
			found = true
			break
		}
	}
	if !found {
		c.Sources.Predefined = append(c.Sources.Predefined, defaultSource)
	}
	return nil
}

func (c *Config) loadSourcePool(r *reader) error {
	var err error
	if c.SourcePool.MaxPoolSize, err = r.intVal("source_pool", "max_pool_size", DefaultMaxPoolSize, 1, 0); err != nil {
		return err
	}
	if c.SourcePool.StatsPoolMaxMultiplier, err = r.intVal("source_pool", "stats_pool_max_multiplier", DefaultStatsPoolMaxMultiplier, 1, 0); err != nil {
		return err
	}
	weighted, err := r.boolVal("source_pool", "weighted_selection_enabled", false)
	if err != nil {
		return err
	}
	if _, ok := r.doc.Get("source_pool", "weighted_selection_enabled"); ok {
		r.warn("[source_pool] weighted_selection_enabled is deprecated; use selection_strategy.")
	}
	strategy := strings.ToLower(strings.TrimSpace(r.str("source_pool", "selection_strategy", DefaultSelectionStrategy)))
	if weighted && strategy == "uniform" {
		strategy = "tiered"
	}
	switch strategy {
	case "uniform", "tiered", "weighted", "softmax":
	default:
		return fmt.Errorf("unknown selection_strategy: %q", strategy)
	}
	c.SourcePool.SelectionStrategy = strategy
	if c.SourcePool.TopTierSize, err = r.intVal("source_pool", "top_tier_size", DefaultTopTierSize, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.TopTierSize > c.SourcePool.MaxPoolSize {
		return fmt.Errorf("[source_pool] top_tier_size must not exceed max_pool_size")
	}
	if c.SourcePool.TopTierLoadPercentage, err = r.intVal("source_pool", "top_tier_load_percentage", DefaultTopTierLoadPercentage, 0, 100); err != nil {
		return err
	}
	if c.SourcePool.CandidatePoolSize, err = r.intVal("source_pool", "candidate_pool_size", DefaultCandidatePoolSize, 1, 0); err != nil {
		return err
	}
	refresh, err := r.floatVal("source_pool", "pool_refresh_seconds", DefaultPoolRefreshSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.PoolRefresh = time.Duration(refresh * float64(time.Second))
	if c.SourcePool.ExplorationSlots, err = r.intVal("source_pool", "exploration_slots", DefaultExplorationSlots, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.SupportsSocks, err = r.boolVal("source_pool", "supports_socks", DefaultSupportsSocks); err != nil {
		return err
	}
	inflight, err := r.floatVal("source_pool", "proxy_inflight_timeout_seconds", DefaultProxyInflightTimeoutSeconds, 0.1, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.ProxyInflightTimeout = time.Duration(inflight * float64(time.Second))
	if c.SourcePool.SelectionWeightFloor, err = r.floatVal("source_pool", "selection_weight_floor", DefaultSelectionWeightFloor, 0.01, math.MaxFloat64); err != nil {
		return err
	}
	if c.SourcePool.SoftmaxTemperature, err = r.floatVal("source_pool", "softmax_temperature", DefaultSoftmaxTemperature, 0.1, math.MaxFloat64); err != nil {
		return err
	}
	if c.SourcePool.PremiumPoolSize, err = r.intVal("source_pool", "premium_pool_size", DefaultPremiumPoolSize, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.PremiumMinUsageCount, err = r.intVal("source_pool", "premium_min_usage_count", DefaultPremiumMinUsageCount, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityPrior, err = r.floatVal("source_pool", "reliability_prior", DefaultReliabilityPrior, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilitySlowAlpha, err = r.floatVal("source_pool", "reliability_slow_alpha", DefaultReliabilitySlowAlpha, 0.0001, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityFastAlpha, err = r.floatVal("source_pool", "reliability_fast_alpha", DefaultReliabilityFastAlpha, 0.0001, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityFastAlpha < c.SourcePool.ReliabilitySlowAlpha {
		return fmt.Errorf("[source_pool] reliability_fast_alpha must be >= reliability_slow_alpha")
	}
	halfLife, err := r.floatVal("source_pool", "reliability_decay_half_life_hours", DefaultReliabilityDecayHalfLife, 0.1, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.ReliabilityDecayHalfLife = time.Duration(halfLife * float64(time.Hour))
	if c.SourcePool.ReliabilityRecentLimit, err = r.intVal("source_pool", "reliability_recent_results_limit", DefaultReliabilityRecentLimit, 1, 0); err != nil {
		return err
	}
	latency, err := r.intVal("source_pool", "max_feedback_latency_ms", DefaultMaxFeedbackLatencyMS, 1, 0)
	if err != nil {
		return err
	}
	c.SourcePool.MaxFeedbackLatencyMS = int64(latency)
	if c.SourcePool.OutageGuardEnabled, err = r.boolVal("source_pool", "outage_guard_enabled", true); err != nil {
		return err
	}
	if c.SourcePool.OutageWindowSize, err = r.intVal("source_pool", "outage_window_size", DefaultOutageWindowSize, 1, 0); err != nil {
		return err
	}
	if c.SourcePool.OutageMinDistinctProxies, err = r.intVal("source_pool", "outage_min_distinct_proxies", DefaultOutageMinDistinctProxies, 1, c.SourcePool.OutageWindowSize); err != nil {
		return err
	}
	if c.SourcePool.OutageHealthyRatio, err = r.floatVal("source_pool", "outage_healthy_baseline_ratio", DefaultOutageHealthyRatio, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageFailureRatio, err = r.floatVal("source_pool", "outage_failure_baseline_ratio", DefaultOutageFailureRatio, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageRecoveryRatio, err = r.floatVal("source_pool", "outage_recovery_baseline_ratio", DefaultOutageRecoveryRatio, 0, 1); err != nil {
		return err
	}
	if !(c.SourcePool.OutageFailureRatio <= c.SourcePool.OutageRecoveryRatio && c.SourcePool.OutageRecoveryRatio <= c.SourcePool.OutageHealthyRatio) {
		return fmt.Errorf("[source_pool] outage ratios must satisfy failure <= recovery <= healthy")
	}
	if c.SourcePool.OutageBaselineAlpha, err = r.floatVal("source_pool", "outage_baseline_alpha", DefaultOutageBaselineAlpha, 0.001, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageFalsePositiveBudget, err = r.floatVal("source_pool", "outage_false_positive_budget", DefaultOutageFalsePositiveBudget, 1e-9, 0.5); err != nil {
		return err
	}
	if c.SourcePool.OutageWindowMaxSize, err = r.intVal("source_pool", "outage_window_max_size", DefaultOutageWindowMaxSize, c.SourcePool.OutageWindowSize, 0); err != nil {
		return err
	}

	overrides, err := loadOverrides(r, c.Sources.Predefined)
	if err != nil {
		return err
	}
	c.SourcePool.Overrides = overrides
	return nil
}

func loadOverrides(r *reader, predefined []string) (map[string]PoolOverride, error) {
	known := map[string]bool{}
	for _, source := range predefined {
		known[source] = true
	}
	overrides := map[string]PoolOverride{}
	for _, section := range r.doc.Sections {
		if !strings.HasPrefix(section, "source_pool.") {
			continue
		}
		source := strings.TrimPrefix(section, "source_pool.")
		if !known[source] {
			return nil, fmt.Errorf("[%s] names a source that is not in [sources] predefined_sources", section)
		}
		override := PoolOverride{}
		for _, key := range r.doc.Options(section) {
			switch key {
			case "candidate_pool_size":
				value, err := r.intVal(section, key, 1, 1, 0)
				if err != nil {
					return nil, err
				}
				override.CandidatePoolSize = &value
			case "exploration_slots":
				value, err := r.intVal(section, key, 0, 0, 0)
				if err != nil {
					return nil, err
				}
				override.ExplorationSlots = &value
			case "softmax_temperature":
				value, err := r.floatVal(section, key, 0.1, 0.1, math.MaxFloat64)
				if err != nil {
					return nil, err
				}
				override.SoftmaxTemperature = &value
			case "supports_socks":
				value, err := r.boolVal(section, key, DefaultSupportsSocks)
				if err != nil {
					return nil, err
				}
				override.SupportsSocks = &value
			default:
				return nil, fmt.Errorf("[%s] %s is not a per-source setting", section, key)
			}
		}
		overrides[source] = override
	}
	return overrides, nil
}
