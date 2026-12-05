package state

import (
	"strconv"

	"github.com/google/uuid"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/routing"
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

// APIStatus is the data behind GET /api/status.
type APIStatus struct {
	ActiveProxies  int
	ReserveProxies int
	PremiumProxies int
	IsValidating   bool
	Guards         map[string]GuardStatus
	UnmatchedTotal int64
}

// Status returns the /api/status view.
func (s *Store) Status() APIStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	guards := make(map[string]GuardStatus, len(s.guards))
	for source, guard := range s.guards {
		guards[source] = GuardStatus{Active: guard.active, PausedUpdates: guard.pausedUpdates}
	}
	return APIStatus{
		ActiveProxies:  len(s.active),
		ReserveProxies: len(s.reserve),
		PremiumProxies: len(s.premium),
		IsValidating:   s.isValidating,
		Guards:         guards,
		UnmatchedTotal: s.unmatched,
	}
}

// SetValidating records whether a validation cycle is running.
func (s *Store) SetValidating(value bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.isValidating = value
}

// SetValidationResult records that a batch committed and whether its target
// quorum was healthy.
func (s *Store) SetValidationResult(now float64, healthy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastValidationSuccess = &now
	s.lastValidationHealthy = healthy
}

// ValidationReady reports whether results were recorded within the window.
func (s *Store) ValidationReady(now float64, maxAge float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastValidationSuccess != nil && now-*s.lastValidationSuccess <= maxAge
}

// QuorumHealthy reports the last batch's target-health verdict.
func (s *Store) QuorumHealthy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastValidationHealthy
}

// FlushReady reports whether an aggregate flush committed within the window.
func (s *Store) FlushReady(now, maxAge float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastFlushSuccess != nil && now-*s.lastFlushSuccess <= maxAge
}

// ReadinessCounts returns what /ready reports about the servable pool.
func (s *Store) ReadinessCounts() (usable int, active int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[string]struct{}, len(s.active)+len(s.reserve))
	for proxy := range s.active {
		seen[proxy] = struct{}{}
	}
	for _, proxy := range s.reserve {
		seen[proxy] = struct{}{}
	}
	return len(seen), len(s.active)
}

// RecordValidationFailure counts one target failure by class.
func (s *Store) RecordValidationFailure(targetIndex int, kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.validationTargetFailures[[2]string{strconv.Itoa(targetIndex), kind}]++
}

// ValidationFailureCounts returns the per-target failure counters.
func (s *Store) ValidationFailureCounts() map[[2]string]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make(map[[2]string]int64, len(s.validationTargetFailures))
	for key, value := range s.validationTargetFailures {
		copied[key] = value
	}
	return copied
}

// Durations returns the diagnostic durations the metrics endpoint exports.
func (s *Store) Durations() (backup, lockHold, planRefresh float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastBackupDuration, s.lastLockHold, s.lastPlanRefreshDuration
}

// SetBackupMetrics records the last backup's timing.
func (s *Store) SetBackupMetrics(duration, lockHold float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastBackupDuration = duration
	s.lastLockHold = lockHold
}

// Snapshot returns the published routing snapshot.
func (s *Store) Snapshot() *routing.Snapshot {
	return s.snapshot.Load()
}

// PremiumList returns the served premium entries.
func (s *Store) PremiumList() []routing.PremiumEntry {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	return append([]routing.PremiumEntry(nil), snapshot.Premium...)
}

// StatCopy returns a copy of one stat, for tests and diagnostics.
func (s *Store) StatCopy(source, proxy string) (domain.ProxyStat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stat := s.statsPool(source)[proxy]
	if stat == nil {
		return domain.ProxyStat{}, false
	}
	return stat.Clone(), true
}

// StatsCopy returns a copy of one source's stats.
func (s *Store) StatsCopy(source string) map[string]domain.ProxyStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make(map[string]domain.ProxyStat, len(s.statsPool(source)))
	for proxy, stat := range s.statsPool(source) {
		copied[proxy] = stat.Clone()
	}
	return copied
}

func newFlushID() string {
	return uuid.NewString()
}
