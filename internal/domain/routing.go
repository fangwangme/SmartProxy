package domain

import "strings"

// IsSocks reports whether the canonical proxy URL uses a SOCKS protocol.
func IsSocks(proxy string) bool {
	return strings.HasPrefix(proxy, "socks4://") || strings.HasPrefix(proxy, "socks5://")
}

// ProxyAllowed reports whether a source that may or may not serve socks can
// serve this proxy URL.
func ProxyAllowed(proxy string, allowSocks bool) bool {
	return allowSocks || !IsSocks(proxy)
}

// Override is one source's pool-shape override. Nil fields inherit the
// [source_pool] value.
type Override struct {
	CandidatePoolSize  *int
	ExplorationSlots   *int
	SoftmaxTemperature *float64
	SupportsSocks      *bool
}

// Shape resolves the effective pool shape for a source.
type Shape struct {
	CandidatePoolSize     int
	ExplorationSlots      int
	SoftmaxTemperature    float64
	SelectionStrategy     string
	SelectionWeightFloor  float64
	TopTierLoadPercentage int
	SupportsSocks         *bool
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

// AllowsSocks reports whether the source may serve socks4/socks5 proxies.
func (s Shape) AllowsSocks(source string) bool {
	if override, ok := s.Overrides[source]; ok && override.SupportsSocks != nil {
		return *override.SupportsSocks
	}
	if s.SupportsSocks != nil {
		return *s.SupportsSocks
	}
	return true
}

// AllowsProxy reports whether the source may serve this proxy URL.
func (s Shape) AllowsProxy(source, proxy string) bool {
	return ProxyAllowed(proxy, s.AllowsSocks(source))
}

// CandidateDraw is one source's pool and the two ways a handout picks from it.
type CandidateDraw struct {
	Pool             []string
	Ranked           []string
	Exploring        []string
	CumWeights       []float64
	ExplorationShare float64
	TopScore         float64
}

// PremiumEntry is one member of the served premium list.
type PremiumEntry struct {
	Proxy  string
	Source string
	Score  float64
}

// Snapshot is the immutable routing state published through an atomic pointer.
type Snapshot struct {
	Pools         map[string]CandidateDraw
	Premium       []PremiumEntry
	Active        map[string]struct{}
	Reserve       []string
	UsableProxies int
}

// GuardStatus is one source's outage-guard state.
type GuardStatus struct {
	Active        bool
	PausedUpdates int64
}

// ValidationCandidate is one proxy row selected for a validation batch.
type ValidationCandidate struct {
	ID    int64
	Proxy Proxy
}

// PremiumGrade is the explicit quality contract of /get-premium-proxy.
func PremiumGrade(stat *ProxyStat, minUsage int64, baseline float64) bool {
	if stat == nil {
		return false
	}
	usage := stat.SuccessCount + stat.FailureCount
	if usage < minUsage {
		return false
	}
	return stat.Score > baseline
}
