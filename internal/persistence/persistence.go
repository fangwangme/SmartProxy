// Package persistence writes and restores the scoring_version = 2 JSON
// snapshot. The format is shared with v3.3.8 in both directions.
package persistence

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// ScoringVersion is the only snapshot version this build writes and trusts.
const ScoringVersion = 2

// Summary is the outcome of a restore attempt.
type Summary struct {
	Status          string
	Timestamp       string
	RestoredSources int
	RestoredProxies int
	SkippedSources  []string
	Message         string
}

// RestoreParams is the policy a restore runs under. AgeTo and Replay are the
// estimator functions the caller supplies, so this package only parses and
// validates the backup format.
type RestoreParams struct {
	Prior        float64
	AgeTo        func(*domain.ProxyStat, float64)
	Replay       func(*domain.ProxyStat, []domain.Result, float64)
	MaxLatencyMS int64
	RecentLimit  int
	Predefined   []string
	Now          float64
	MaxAge       time.Duration
}

type rawSnapshot struct {
	ScoringVersion json.RawMessage            `json:"scoring_version"`
	Timestamp      json.RawMessage            `json:"timestamp"`
	SourceStats    map[string]json.RawMessage `json:"source_stats"`
}

type rawStat struct {
	QualitySlow      json.RawMessage `json:"quality_slow"`
	QualityFast      json.RawMessage `json:"quality_fast"`
	QualityUpdatedTS json.RawMessage `json:"quality_updated_ts"`
	SuccessCount     json.RawMessage `json:"success_count"`
	FailureCount     json.RawMessage `json:"failure_count"`
	RecentResults    json.RawMessage `json:"recent_results"`
	AvgLatencyMS     json.RawMessage `json:"avg_latency_ms"`
	LastFeedbackTS   json.RawMessage `json:"last_feedback_ts"`
	HandoutCount     json.RawMessage `json:"handout_count"`
	LastHandedOutTS  json.RawMessage `json:"last_handed_out_ts"`
}

// Restore reads a snapshot and returns the normalized stats. A missing file,
// an unreadable timestamp or a snapshot older than MaxAge is a skip, not an
// error.
func Restore(path string, p RestoreParams) (map[string]map[string]domain.ProxyStat, Summary, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, Summary{Status: "skipped", Message: "no backup file"}, nil
	}
	if err != nil {
		return nil, Summary{}, err
	}
	var raw rawSnapshot
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, Summary{}, fmt.Errorf("parse backup: %w", err)
	}
	if raw.SourceStats == nil {
		raw.SourceStats = map[string]json.RawMessage{}
	}
	timestampRaw := jsonString(raw.Timestamp)
	generated, ok := parseTimestamp(timestampRaw)
	if !ok {
		return nil, Summary{Status: "skipped", Message: "no usable timestamp", Timestamp: timestampRaw}, nil
	}
	age := time.Unix(int64(p.Now), 0).Sub(generated)
	if age > p.MaxAge {
		return nil, Summary{Status: "skipped", Message: "too old", Timestamp: timestampRaw}, nil
	}
	trustDerived := jsonInteger(raw.ScoringVersion) == ScoringVersion

	predefined := map[string]bool{}
	for _, source := range p.Predefined {
		predefined[source] = true
	}
	restored := map[string]map[string]domain.ProxyStat{}
	summary := Summary{Status: "success", Timestamp: timestampRaw}
	for source, rawSource := range raw.SourceStats {
		if !predefined[source] {
			summary.SkippedSources = append(summary.SkippedSources, source)
			continue
		}
		var proxies map[string]json.RawMessage
		if err := json.Unmarshal(rawSource, &proxies); err != nil {
			return nil, Summary{}, fmt.Errorf("backup source %s must map proxy URLs to stats: %w", source, err)
		}
		pool := make(map[string]domain.ProxyStat, len(proxies))
		for proxy, rawStatData := range proxies {
			var rawValue rawStat
			if err := json.Unmarshal(rawStatData, &rawValue); err != nil {
				return nil, Summary{}, fmt.Errorf("backup stat for %s/%s must be an object: %w", source, proxy, err)
			}
			stat := normalizeStat(rawValue, trustDerived, p)
			pool[proxy] = stat
		}
		restored[source] = pool
		summary.RestoredSources++
		summary.RestoredProxies += len(pool)
	}
	sort.Strings(summary.SkippedSources)
	return restored, summary, nil
}

func normalizeStat(raw rawStat, trustDerived bool, p RestoreParams) domain.ProxyStat {
	stat := domain.ProxyStat{
		Score:        100 * p.Prior,
		QualitySlow:  p.Prior,
		QualityFast:  p.Prior,
		SuccessCount: nonNegativeInt(raw.SuccessCount),
		FailureCount: nonNegativeInt(raw.FailureCount),
	}
	rawResults := jsonArray(raw.RecentResults)
	if len(rawResults) > p.RecentLimit {
		rawResults = rawResults[len(rawResults)-p.RecentLimit:]
	}
	for _, rawResult := range rawResults {
		if result, ok := normalizeResult(rawResult, p.Now, p.MaxLatencyMS); ok {
			stat.RecentResults = append(stat.RecentResults, result)
		}
	}
	sort.SliceStable(stat.RecentResults, func(i, j int) bool { return stat.RecentResults[i].TS < stat.RecentResults[j].TS })

	if latency, ok := coerceLatency(raw.AvgLatencyMS, p.MaxLatencyMS); ok {
		stat.AvgLatencyMS = &latency
	}
	if feedbackTS, ok := coerceTimestamp(raw.LastFeedbackTS, p.Now); ok {
		stat.LastFeedbackTS = &feedbackTS
	}
	if stat.LastFeedbackTS == nil && len(stat.RecentResults) > 0 {
		latest := stat.RecentResults[0].TS
		for _, result := range stat.RecentResults[1:] {
			if result.TS > latest {
				latest = result.TS
			}
		}
		stat.LastFeedbackTS = &latest
	}
	stat.HandoutCount = nonNegativeInt(raw.HandoutCount)
	if handedOut, ok := coerceTimestamp(raw.LastHandedOutTS, p.Now); ok {
		stat.LastHandedOutTS = &handedOut
	}

	slow, slowOK := coerceProbability(raw.QualitySlow)
	fast, fastOK := coerceProbability(raw.QualityFast)
	updated, updatedOK := coerceTimestamp(raw.QualityUpdatedTS, p.Now)
	if trustDerived && slowOK && fastOK && updatedOK {
		stat.QualitySlow = slow
		stat.QualityFast = fast
		stat.QualityUpdatedTS = &updated
		p.AgeTo(&stat, p.Now)
	} else if len(stat.RecentResults) > 0 {
		p.Replay(&stat, stat.RecentResults, p.Now)
	}
	// Counters alone carry no order; without derived state or raw results the
	// proxy starts at the prior while keeping its lifetime counters.
	return stat
}

func normalizeResult(raw json.RawMessage, now float64, maxLatencyMS int64) (domain.Result, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || len(items) < 3 {
		return domain.Result{}, false
	}
	timestamp, ok := coerceTimestamp(items[0], now)
	if !ok {
		return domain.Result{}, false
	}
	success, ok := coerceBool(items[1])
	if !ok {
		return domain.Result{}, false
	}
	var latency *float64
	if string(items[2]) != "null" {
		value, ok := coerceLatency(items[2], maxLatencyMS)
		if !ok {
			return domain.Result{}, false
		}
		latency = &value
	}
	return domain.Result{TS: timestamp, Success: success, Latency: latency}, true
}

func nonNegativeInt(raw json.RawMessage) int64 {
	value, ok := jsonNumber(raw)
	if !ok || value < 0 || value != math.Trunc(value) || value > math.MaxInt64 {
		return 0
	}
	return int64(value)
}

func coerceTimestamp(raw json.RawMessage, now float64) (float64, bool) {
	value, ok := jsonNumber(raw)
	if !ok || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 {
		return 0, false
	}
	if value > now {
		value = now
	}
	return value, true
}

func coerceLatency(raw json.RawMessage, maxLatencyMS int64) (float64, bool) {
	value, ok := jsonNumber(raw)
	if !ok || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 || value > float64(maxLatencyMS) {
		return 0, false
	}
	return math.Trunc(value), true
}

func coerceProbability(raw json.RawMessage) (float64, bool) {
	value, ok := jsonNumber(raw)
	if !ok || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 || value > 1 {
		return 0, false
	}
	return value, true
}

func coerceBool(raw json.RawMessage) (bool, bool) {
	text := string(raw)
	switch text {
	case "true":
		return true, true
	case "false":
		return false, true
	case "0":
		return false, true
	case "1":
		return true, true
	default:
		return false, false
	}
}

func jsonNumber(raw json.RawMessage) (float64, bool) {
	text := string(raw)
	if text == "" || text == "null" || text == "true" || text == "false" || text[0] == '"' {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func jsonInteger(raw json.RawMessage) int64 {
	value, ok := jsonNumber(raw)
	if !ok || value != math.Trunc(value) || value > math.MaxInt64 || value < math.MinInt64 {
		return 0
	}
	return int64(value)
}

func jsonString(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func jsonArray(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var value []json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func parseTimestamp(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, true
	}
	layouts := []string{
		"2006-01-02T15:04:05.999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if parsed, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

type wireResult [3]any

type wireStat struct {
	Score            float64      `json:"score"`
	QualitySlow      float64      `json:"quality_slow"`
	QualityFast      float64      `json:"quality_fast"`
	QualityUpdatedTS *float64     `json:"quality_updated_ts"`
	SuccessCount     int64        `json:"success_count"`
	FailureCount     int64        `json:"failure_count"`
	RecentResults    []wireResult `json:"recent_results"`
	AvgLatencyMS     *float64     `json:"avg_latency_ms"`
	LastFeedbackTS   *float64     `json:"last_feedback_ts"`
	HandoutCount     int64        `json:"handout_count"`
	LastHandedOutTS  *float64     `json:"last_handed_out_ts"`
}

type wireSnapshot struct {
	ScoringVersion int                            `json:"scoring_version"`
	Timestamp      string                         `json:"timestamp"`
	SourceStats    map[string]map[string]wireStat `json:"source_stats"`
}

func toWire(stats map[string]map[string]domain.ProxyStat) wireSnapshot {
	snapshot := wireSnapshot{
		ScoringVersion: ScoringVersion,
		SourceStats:    make(map[string]map[string]wireStat, len(stats)),
	}
	for source, pool := range stats {
		wirePool := make(map[string]wireStat, len(pool))
		for proxy, stat := range pool {
			results := make([]wireResult, 0, len(stat.RecentResults))
			for _, result := range stat.RecentResults {
				var latency any
				if result.Latency != nil {
					latency = int64(*result.Latency)
				}
				results = append(results, wireResult{result.TS, result.Success, latency})
			}
			wirePool[proxy] = wireStat{
				Score:            stat.Score,
				QualitySlow:      stat.QualitySlow,
				QualityFast:      stat.QualityFast,
				QualityUpdatedTS: stat.QualityUpdatedTS,
				SuccessCount:     stat.SuccessCount,
				FailureCount:     stat.FailureCount,
				RecentResults:    results,
				AvgLatencyMS:     stat.AvgLatencyMS,
				LastFeedbackTS:   stat.LastFeedbackTS,
				HandoutCount:     stat.HandoutCount,
				LastHandedOutTS:  stat.LastHandedOutTS,
			}
		}
		snapshot.SourceStats[source] = wirePool
	}
	return snapshot
}

// Write encodes the stats and replaces the destination atomically: temp file,
// fsync, rename, directory fsync.
func Write(ctx context.Context, path string, stats map[string]map[string]domain.ProxyStat, now time.Time) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, 0, err
	}
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return 0, 0, err
	}
	tempPath := file.Name()
	cleanup := func() {
		file.Close()
		os.Remove(tempPath)
	}
	snapshot := toWire(stats)
	snapshot.Timestamp = now.Format(time.RFC3339Nano)
	writer := bufio.NewWriterSize(file, 256*1024)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(snapshot); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := writer.Flush(); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := file.Sync(); err != nil {
		cleanup()
		return 0, 0, err
	}
	if err := file.Close(); err != nil {
		os.Remove(tempPath)
		return 0, 0, err
	}
	if err := os.Rename(tempPath, path); err != nil {
		os.Remove(tempPath)
		return 0, 0, err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	total := 0
	for _, pool := range stats {
		total += len(pool)
	}
	return len(stats), total, nil
}
