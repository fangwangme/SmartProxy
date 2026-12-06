package state

import (
	"strconv"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/scoring"
)

// FeedbackOutcome and FeedbackResult are the domain wire outcomes.
type FeedbackOutcome = domain.FeedbackOutcome

const (
	FeedbackAccepted  = domain.FeedbackAccepted
	FeedbackUnscored  = domain.FeedbackUnscored
	FeedbackDuplicate = domain.FeedbackDuplicate
	FeedbackMismatch  = domain.FeedbackMismatch
)

type FeedbackResult = domain.FeedbackResult

type debugEntry struct {
	message string
	args    []any
}

// ProcessFeedback scores one report. The API boundary has already validated
// the wire types; this function owns every reputation decision.
func (s *Store) ProcessFeedback(source, proxy string, status int, latency *float64, failureKind, handoutID string) FeedbackResult {
	source = s.NormalizeSource(source)
	now := s.clock()
	s.mu.Lock()
	var debugLogs []debugEntry
	logDebug := func(message string, args ...any) {
		if !s.debug {
			return
		}
		debugLogs = append(debugLogs, debugEntry{message: message, args: args})
	}
	defer func() {
		for _, entry := range debugLogs {
			s.logger.Debug(entry.message, entry.args...)
		}
	}()
	defer s.mu.Unlock()

	matched := false
	unknownID := false
	if handoutID != "" {
		if lease, ok := s.leases[handoutID]; ok {
			if lease.Expires <= now {
				// Expired but not yet swept from the stat queue: the report is
				// a late one, so the id is unknown.
				delete(s.leases, handoutID)
				unknownID = true
			} else if lease.Source != source || lease.Proxy != proxy {
				s.mismatch++
				logDebug("feedback mismatch", "source", source, "proxy", proxy, "handout_id", handoutID)
				return FeedbackResult{Outcome: FeedbackMismatch}
			} else {
				s.closeLeaseLocked(lease, now)
				matched = true
			}
		} else if s.isDuplicateLocked(handoutID, now) {
			s.duplicate++
			logDebug("feedback duplicate", "source", source, "proxy", proxy, "handout_id", handoutID)
			return FeedbackResult{Outcome: FeedbackDuplicate}
		} else {
			unknownID = true
		}
	}

	success, scored := classifyStatus(status)
	if !scored {
		s.acceptedUnscored++
		stat := s.statsPool(source)[proxy]
		switch {
		case matched:
		case unknownID:
			s.countUnmatchedLocked(source, proxy, "unknown handout", &debugLogs)
		case handoutID != "":
			s.countUnmatchedLocked(source, proxy, "no handout", &debugLogs)
		default:
			if stat == nil || !s.closeOldestLocked(stat, now) {
				s.countUnmatchedLocked(source, proxy, "no handout", &debugLogs)
			}
		}
		logDebug("feedback unscored", "source", source, "proxy", proxy, "status", status)
		s.warnUnscoredLocked(source, status)
		return FeedbackResult{Outcome: FeedbackUnscored}
	}

	minute := int64(now) / 60
	counts := s.minuteBuffer[minute]
	if counts == nil {
		counts = map[string]*minuteCounts{}
		s.minuteBuffer[minute] = counts
		s.pruneMinuteBufferLocked(minute)
	}
	sourceCounts := counts[source]
	if sourceCounts == nil {
		sourceCounts = &minuteCounts{}
		counts[source] = sourceCounts
	}
	if success {
		sourceCounts.success++
		s.acceptedSuccess++
	} else {
		sourceCounts.failure++
		s.acceptedFailure++
	}

	reportedStat := s.statsPool(source)[proxy]
	if !matched {
		if unknownID {
			s.countUnmatchedLocked(source, proxy, "unknown handout", &debugLogs)
		} else if reportedStat == nil {
			s.countUnmatchedLocked(source, proxy, "unknown proxy", &debugLogs)
		} else if !s.closeOldestLocked(reportedStat, now) {
			s.countUnmatchedLocked(source, proxy, "no handout", &debugLogs)
		}
	}

	// Journal every stat this report is about to mutate before the outage
	// window can close: the values belong to the window that is ending, not to
	// the next one. The candidate set is known before observation; whether the
	// mutation happens at all is decided after it.
	armed := s.guardArmedLocked(source)
	pausedAtEntry := s.guardActiveLocked(source)
	var candidates []string
	deadFanOut := !success && failureKind == "dead"
	switch {
	case pausedAtEntry:
	case deadFanOut:
		for _, candidate := range s.p.PredefinedSources {
			if _, tracked := s.statsPool(candidate)[proxy]; tracked && !s.guardActiveLocked(candidate) {
				candidates = append(candidates, candidate)
			}
		}
		if len(candidates) == 0 {
			candidates = []string{source}
		}
	default:
		candidates = []string{source}
	}
	if armed {
		for _, target := range candidates {
			if stat := s.statsPool(target)[proxy]; stat != nil {
				s.journalLocked(source, target, proxy, stat)
			}
		}
	}

	paused := s.observeOutageLocked(source, proxy, success)
	targets := candidates
	if paused {
		targets = nil
	}

	premiumChanged := false
	for _, target := range targets {
		if s.guardActiveLocked(target) {
			continue
		}
		stat := s.statsPool(target)[proxy]
		if stat == nil {
			continue
		}
		removed, before, after := s.applyFeedbackLocked(source, target, proxy, stat, success, latency, now)
		premiumChanged = premiumChanged || removed
		logDebug("feedback scored",
			"source", target, "proxy", proxy, "success", success,
			"score_before", before, "score_after", after)
	}
	if premiumChanged {
		s.publishPremiumLocked()
	}
	return FeedbackResult{Outcome: FeedbackAccepted}
}

// classifyStatus implements the client status protocol: 100 and 7 are
// successes, 4 is a failure, anything else is accepted but not scored.
func classifyStatus(status int) (success bool, scored bool) {
	switch status {
	case 100, 7:
		return true, true
	case 4:
		return false, true
	default:
		return false, false
	}
}

func (s *Store) countUnmatchedLocked(source, proxy, reason string, debugLogs *[]debugEntry) {
	s.unmatched++
	if !s.debug {
		return
	}
	*debugLogs = append(*debugLogs, debugEntry{
		message: "feedback unmatched",
		args:    []any{"source", source, "proxy", proxy, "reason", reason},
	})
}

func (s *Store) warnUnscoredLocked(source string, status int) {
	key := [2]string{source, strconv.Itoa(status)}
	if _, warned := s.warnedUnscored[key]; warned {
		return
	}
	if len(s.warnedUnscored) >= 256 {
		return
	}
	s.warnedUnscored[key] = struct{}{}
	s.logger.Warn("feedback status is outside the protocol; accepted but not scored",
		"source", source, "status", status)
}

func (s *Store) applyFeedbackLocked(reportingSource, source, proxy string, stat *domain.ProxyStat, success bool, latency *float64, now float64) (bool, float64, float64) {
	if success {
		stat.SuccessCount++
		if latency != nil {
			if stat.AvgLatencyMS == nil {
				value := *latency
				stat.AvgLatencyMS = &value
			} else {
				const alpha = 0.3
				value := alpha*(*latency) + (1-alpha)*(*stat.AvgLatencyMS)
				stat.AvgLatencyMS = &value
			}
		}
	} else {
		stat.FailureCount++
	}
	stat.RecentResults = append(stat.RecentResults, domain.Result{TS: now, Success: success, Latency: latency})
	if limit := s.p.Scoring.RecentLimit; len(stat.RecentResults) > limit {
		stat.RecentResults = append([]domain.Result(nil), stat.RecentResults[len(stat.RecentResults)-limit:]...)
	}
	stat.LastFeedbackTS = &now
	oldScore := stat.Score
	scoring.Update(stat, s.p.Scoring, success, now)
	s.premiumDirty = true
	removed := false
	if !domain.PremiumGrade(stat, s.p.PremiumMinUsage, s.p.Baseline) {
		removed = s.removePremiumLocked(reportingSource, source, proxy)
	}
	return removed, oldScore, stat.Score
}

// removePremiumLocked demotes one premium entry, journaling it on the
// reporting source's guard when that guard is armed.
func (s *Store) removePremiumLocked(reportingSource, source, proxy string) bool {
	if s.premiumByProxy[proxy] != source {
		return false
	}
	var removed domain.PremiumEntry
	found := false
	kept := s.premium[:0]
	for _, entry := range s.premium {
		if entry.Proxy == proxy && entry.Source == source {
			removed = entry
			found = true
			continue
		}
		kept = append(kept, entry)
	}
	if !found {
		return false
	}
	s.premium = kept
	delete(s.premiumByProxy, proxy)
	if guard := s.guards[reportingSource]; guard != nil && !guard.active && guard.previousWindowHealthy {
		guard.removedPremium = append(guard.removedPremium, removed)
	}
	return true
}

func (s *Store) journalLocked(reportingSource, source, proxy string, stat *domain.ProxyStat) {
	guard := s.guardFor(reportingSource)
	key := statKey{source: source, proxy: proxy}
	if _, exists := guard.journal[key]; exists {
		return
	}
	guard.journal[key] = snapshotStat(stat)
}

func (s *Store) pruneLeases(stat *domain.ProxyStat, now float64) {
	index := 0
	for index < len(stat.Leases) {
		lease := stat.Leases[index]
		if lease.Closed {
			index++
			continue
		}
		if lease.Expires > now {
			break
		}
		delete(s.leases, lease.ID)
		index++
	}
	if index > 0 {
		for position := 0; position < index; position++ {
			stat.Leases[position] = nil
		}
		stat.Leases = stat.Leases[index:]
	}
}

func (s *Store) closeLeaseLocked(lease *domain.Lease, now float64) {
	lease.Closed = true
	delete(s.leases, lease.ID)
	s.addDedupLocked(lease.ID, now)
}

func (s *Store) closeOldestLocked(stat *domain.ProxyStat, now float64) bool {
	s.pruneLeases(stat, now)
	for _, lease := range stat.Leases {
		if !lease.Closed {
			s.closeLeaseLocked(lease, now)
			return true
		}
	}
	return false
}

func (s *Store) isDuplicateLocked(id string, now float64) bool {
	closedAt, ok := s.dedup[id]
	if !ok {
		return false
	}
	if now-closedAt > s.p.DedupTTL.Seconds() {
		delete(s.dedup, id)
		return false
	}
	return true
}

func (s *Store) ensureDedupRingLocked(limit int) {
	if len(s.dedupRing) == limit {
		return
	}
	ring := make([]string, limit)
	count := s.dedupCount
	if count > limit {
		for index := 0; index < count-limit; index++ {
			oldest := s.dedupRing[(s.dedupHead+index)%len(s.dedupRing)]
			delete(s.dedup, oldest)
		}
		s.dedupHead = (s.dedupHead + count - limit) % len(s.dedupRing)
		count = limit
	}
	for index := 0; index < count; index++ {
		ring[index] = s.dedupRing[(s.dedupHead+index)%len(s.dedupRing)]
	}
	s.dedupRing = ring
	s.dedupHead = 0
	s.dedupCount = count
}

func (s *Store) addDedupLocked(id string, now float64) {
	ttl := s.p.DedupTTL.Seconds()
	limit := s.p.DedupCap
	if limit < 1 {
		limit = 1
	}
	s.ensureDedupRingLocked(limit)
	// Bound the ring, not just the map: an id deleted by TTL still sits in
	// the ring until its turn comes, so counting only the map let the ring
	// grow without limit over a long uptime.
	for s.dedupCount >= limit {
		oldest := s.dedupRing[s.dedupHead]
		s.dedupRing[s.dedupHead] = ""
		s.dedupHead = (s.dedupHead + 1) % limit
		s.dedupCount--
		closedAt, ok := s.dedup[oldest]
		if !ok {
			continue
		}
		if now-closedAt < ttl {
			s.dedupEvictions++
		}
		delete(s.dedup, oldest)
	}
	index := (s.dedupHead + s.dedupCount) % limit
	s.dedupRing[index] = id
	s.dedupCount++
	s.dedup[id] = now
}

func (s *Store) guardActiveLocked(source string) bool {
	if !s.p.Outage.Enabled {
		return false
	}
	guard := s.guards[source]
	return guard != nil && guard.active
}

func (s *Store) guardArmedLocked(source string) bool {
	if !s.p.Outage.Enabled {
		return false
	}
	guard := s.guards[source]
	return guard != nil && !guard.active && guard.previousWindowHealthy
}

func snapshotStat(stat *domain.ProxyStat) statSnapshot {
	snapshot := statSnapshot{
		score:            stat.Score,
		qualitySlow:      stat.QualitySlow,
		qualityFast:      stat.QualityFast,
		qualityUpdatedTS: cloneFloat(stat.QualityUpdatedTS),
		successCount:     stat.SuccessCount,
		failureCount:     stat.FailureCount,
		avgLatencyMS:     cloneFloat(stat.AvgLatencyMS),
		lastFeedbackTS:   cloneFloat(stat.LastFeedbackTS),
	}
	if stat.RecentResults != nil {
		snapshot.recentResults = append([]domain.Result(nil), stat.RecentResults...)
	}
	return snapshot
}

func applyStatSnapshot(stat *domain.ProxyStat, snapshot statSnapshot) {
	stat.Score = snapshot.score
	stat.QualitySlow = snapshot.qualitySlow
	stat.QualityFast = snapshot.qualityFast
	stat.QualityUpdatedTS = cloneFloat(snapshot.qualityUpdatedTS)
	stat.SuccessCount = snapshot.successCount
	stat.FailureCount = snapshot.failureCount
	stat.AvgLatencyMS = cloneFloat(snapshot.avgLatencyMS)
	stat.LastFeedbackTS = cloneFloat(snapshot.lastFeedbackTS)
	stat.RecentResults = append([]domain.Result(nil), snapshot.recentResults...)
}

func cloneFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copyValue := *value
	return &copyValue
}
