package state

import (
	"github.com/fangwangme/SmartProxy/internal/domain"
)

// CopyForBackup returns a point-in-time value copy of every source's stats,
// with tentative outage-window mutations replaced by their journalled values.
// Leases are omitted: they cannot outlive the process that granted them.
func (s *Store) CopyForBackup() map[string]map[string]domain.ProxyStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := make(map[string]map[string]domain.ProxyStat, len(s.stats))
	for source, pool := range s.stats {
		copied := make(map[string]domain.ProxyStat, len(pool))
		for proxy, stat := range pool {
			copied[proxy] = stat.Clone()
		}
		snapshot[source] = copied
	}
	for _, guard := range s.guards {
		if guard.active || !guard.previousWindowHealthy {
			continue
		}
		for key, committed := range guard.journal {
			pool := snapshot[key.source]
			if pool == nil {
				continue
			}
			stat, ok := pool[key.proxy]
			if !ok {
				continue
			}
			applySnapshotValue(&stat, committed)
			pool[key.proxy] = stat
		}
	}
	return snapshot
}

func applySnapshotValue(stat *domain.ProxyStat, snapshot statSnapshot) {
	applyStatSnapshot(stat, snapshot)
}

// Restore replaces the stats of every source present in the snapshot. The
// snapshot is already normalized by the persistence layer.
func (s *Store) Restore(stats map[string]map[string]domain.ProxyStat) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for source, restored := range stats {
		pool := make(map[string]*domain.ProxyStat, len(restored))
		for proxy, stat := range restored {
			copied := stat.Clone()
			copied.Leases = nil
			pool[proxy] = &copied
		}
		s.stats[source] = pool
	}
	// Restored handouts belong to a process that is gone. Any feedback that
	// echoes one of their ids is unmatched, which is exactly what it is.
	s.leases = map[string]*domain.Lease{}
	s.dedup = map[string]float64{}
	s.dedupRing = nil
	s.pendingPools = nil
	s.guards = map[string]*guard{}
}
