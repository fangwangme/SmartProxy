package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"
)

const (
	statsCacheMaxEntries = 256
	statsCacheMaxBytes   = 64 << 20
	currentStatsTTL      = 10 * time.Second
	// Keep a day mutable briefly past local midnight so the 23:59 minute
	// aggregate finishes flushing before the day is cached permanently.
	historicalStatsGrace = 5 * time.Minute
)

type statsCacheEntry struct {
	data    []byte
	etag    string
	expires time.Time
	stored  time.Time
	size    int
}

func (s *Server) cachedStatsEntry(key string) *statsCacheEntry {
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	entry := s.statsCache[key]
	if entry == nil {
		return nil
	}
	if !entry.expires.IsZero() && !time.Now().Before(entry.expires) {
		delete(s.statsCache, key)
		s.statsCacheBytes -= entry.size
		return nil
	}
	return entry
}

func (s *Server) storeStatsEntry(key string, start time.Time, payload any) (*statsCacheEntry, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(payload); err != nil {
		return nil, err
	}
	data := buffer.Bytes()
	sum := sha256.Sum256(data)
	now := time.Now()
	entry := &statsCacheEntry{
		data:    data,
		etag:    `"` + hex.EncodeToString(sum[:12]) + `"`,
		expires: statsCacheExpires(start, now),
		stored:  now,
		size:    len(data),
	}

	if entry.size > statsCacheMaxBytes {
		return entry, nil
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	if s.statsCache == nil {
		s.statsCache = make(map[string]*statsCacheEntry)
	}
	if previous := s.statsCache[key]; previous != nil {
		s.statsCacheBytes -= previous.size
	}
	for len(s.statsCache) >= statsCacheMaxEntries || s.statsCacheBytes+entry.size > statsCacheMaxBytes {
		var oldestKey string
		var oldest time.Time
		for candidate, cached := range s.statsCache {
			if candidate == key {
				continue
			}
			if oldestKey == "" || cached.stored.Before(oldest) {
				oldestKey, oldest = candidate, cached.stored
			}
		}
		if oldestKey == "" {
			break
		}
		s.statsCacheBytes -= s.statsCache[oldestKey].size
		delete(s.statsCache, oldestKey)
	}
	s.statsCache[key] = entry
	s.statsCacheBytes += entry.size
	return entry, nil
}

func statsCacheExpires(start, now time.Time) time.Time {
	end := start.AddDate(0, 0, 1)
	if now.Before(end.Add(historicalStatsGrace)) {
		return now.Add(currentStatsTTL)
	}
	return time.Time{}
}

// serveStats answers from the cache before touching the service. Historical
// dates past the midnight flush grace are immutable; the current day is valid
// for ten seconds. A conditional request with the matching ETag gets 304 and
// no body.
func (s *Server) serveStats(writer http.ResponseWriter, request *http.Request, start time.Time, load func() (any, error)) {
	key := request.URL.RequestURI()
	if entry := s.cachedStatsEntry(key); entry != nil {
		s.writeStatsEntry(writer, request, entry)
		return
	}
	payload, err := load()
	if err != nil {
		writeStatsError(writer)
		return
	}
	entry, err := s.storeStatsEntry(key, start, payload)
	if err != nil {
		writeError(writer, http.StatusInternalServerError, "Failed to encode statistics.")
		return
	}
	s.writeStatsEntry(writer, request, entry)
}

func (s *Server) writeStatsEntry(writer http.ResponseWriter, request *http.Request, entry *statsCacheEntry) {
	writer.Header().Set("ETag", entry.etag)
	if entry.expires.IsZero() {
		writer.Header().Set("Cache-Control", "public, max-age=86400")
	} else {
		writer.Header().Set("Cache-Control", "max-age=10")
	}
	if request.Header.Get("If-None-Match") == entry.etag {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(entry.data)
}
