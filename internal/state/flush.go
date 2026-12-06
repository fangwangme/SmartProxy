package state

// MinuteRecord is one source's aggregate for one absolute minute.
type MinuteRecord struct {
	Minute  int64
	Source  string
	Success int64
	Failure int64
}

// PrepareFlush snapshots the eligible minute aggregates. A retry returns the
// same flush id and records, so the database's ledger can make it idempotent.
func (s *Store) PrepareFlush(includeCurrent bool, now float64) (string, []MinuteRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flushPending != nil {
		return s.flushPending.id, append([]MinuteRecord(nil), s.flushPending.records...)
	}
	currentMinute := int64(now) / 60
	var records []MinuteRecord
	for minute, bySource := range s.minuteBuffer {
		if !includeCurrent && minute >= currentMinute {
			continue
		}
		for source, counts := range bySource {
			if counts.success == 0 && counts.failure == 0 {
				continue
			}
			records = append(records, MinuteRecord{
				Minute:  minute,
				Source:  source,
				Success: counts.success,
				Failure: counts.failure,
			})
		}
	}
	if len(records) == 0 {
		return "", nil
	}
	s.flushPending = &flushPending{id: newFlushID(), records: records}
	return s.flushPending.id, append([]MinuteRecord(nil), records...)
}

// CommitFlush acknowledges a committed flush. Feedback that arrived while the
// transaction was in flight is subtracted from the committed snapshot, not
// deleted, so it remains queued exactly once.
func (s *Store) CommitFlush(records []MinuteRecord, now float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		bySource := s.minuteBuffer[record.Minute]
		if bySource == nil {
			continue
		}
		counts := bySource[record.Source]
		if counts == nil {
			continue
		}
		counts.success -= record.Success
		counts.failure -= record.Failure
		if counts.success <= 0 && counts.failure <= 0 {
			delete(bySource, record.Source)
		}
		if len(bySource) == 0 {
			delete(s.minuteBuffer, record.Minute)
		}
	}
	s.flushPending = nil
}

// pruneMinuteBufferLocked drops the oldest minute bucket once the retention
// window is exceeded. The caller holds s.mu. Dropping is counted and logged so
// a long database outage is visible instead of silently losing statistics.
func (s *Store) pruneMinuteBufferLocked(current int64) {
	for len(s.minuteBuffer) > feedbackBufferMaxMinutes {
		oldest := int64(-1)
		for minute := range s.minuteBuffer {
			if oldest < 0 || minute < oldest {
				oldest = minute
			}
		}
		if oldest < 0 || oldest == current {
			return
		}
		bySource := s.minuteBuffer[oldest]
		var droppedSuccess, droppedFailure int64
		for _, counts := range bySource {
			if counts.success == 0 && counts.failure == 0 {
				continue
			}
			s.feedbackDropped++
			s.feedbackDroppedSuccess += counts.success
			s.feedbackDroppedFailure += counts.failure
			droppedSuccess += counts.success
			droppedFailure += counts.failure
		}
		delete(s.minuteBuffer, oldest)
		if droppedSuccess != 0 || droppedFailure != 0 {
			s.logger.Warn("feedback buffer retention exceeded; dropping the oldest minute",
				"minute", oldest, "success", droppedSuccess, "failure", droppedFailure)
		}
	}
}

// BufferDropped reports the source-minute aggregates discarded by the
// retention bound, with the success and failure counts they carried.
func (s *Store) BufferDropped() (entries, success, failure int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.feedbackDropped, s.feedbackDroppedSuccess, s.feedbackDroppedFailure
}

// BufferStats reports the queued minute aggregates and the oldest one's age.
func (s *Store) BufferStats(now float64) (entries int, oldestAge float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	oldest := int64(-1)
	for minute, bySource := range s.minuteBuffer {
		nonEmpty := false
		for _, counts := range bySource {
			if counts.success != 0 || counts.failure != 0 {
				nonEmpty = true
				entries++
			}
		}
		if nonEmpty && (oldest < 0 || minute < oldest) {
			oldest = minute
		}
	}
	if oldest < 0 {
		return entries, 0
	}
	age := now - float64(oldest*60)
	if age < 0 {
		age = 0
	}
	return entries, age
}
