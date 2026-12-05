package state

import (
	"github.com/google/uuid"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Counters is one snapshot of the public feedback counters.
type Counters struct {
	AcceptedSuccess  int64
	AcceptedFailure  int64
	AcceptedUnscored int64
	Unmatched        int64
	Duplicate        int64
	Mismatch         int64
	DedupEvictions   int64
}

// Counters returns the feedback counters.
func (s *Store) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Counters{
		AcceptedSuccess:  s.acceptedSuccess,
		AcceptedFailure:  s.acceptedFailure,
		AcceptedUnscored: s.acceptedUnscored,
		Unmatched:        s.unmatched,
		Duplicate:        s.duplicate,
		Mismatch:         s.mismatch,
		DedupEvictions:   s.dedupEvictions,
	}
}

// PoolCounts returns the current servable-pool sizes: distinct usable proxies,
// active proxies, reserve entries and premium entries.
func (s *Store) PoolCounts() (usable int, active int, reserve int, premium int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]struct{}, len(s.active)+len(s.reserve))
	for proxy := range s.active {
		seen[proxy] = struct{}{}
	}
	for _, proxy := range s.reserve {
		seen[proxy] = struct{}{}
	}
	return len(seen), len(s.active), len(s.reserve), len(s.premium)
}

// GuardStates returns every configured source's outage-guard state.
func (s *Store) GuardStates() map[string]domain.GuardStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	states := make(map[string]domain.GuardStatus, len(s.p.PredefinedSources))
	for _, source := range s.p.PredefinedSources {
		states[source] = domain.GuardStatus{}
	}
	for source, guard := range s.guards {
		states[source] = domain.GuardStatus{Active: guard.active, PausedUpdates: guard.pausedUpdates}
	}
	return states
}

func newFlushID() string {
	return uuid.NewString()
}
