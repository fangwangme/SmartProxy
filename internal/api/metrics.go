package api

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func (s *Server) handleMetrics(writer http.ResponseWriter, request *http.Request) {
	status := s.service.Status()
	counters := s.service.Counters()
	totalRequests := counters.AcceptedSuccess + counters.AcceptedFailure
	successRate := 0.0
	if totalRequests > 0 {
		successRate = float64(counters.AcceptedSuccess) / float64(totalRequests) * 100
	}
	backupDuration, lockHold, planRefresh := s.service.Durations()
	pending := s.service.PendingJobs()
	now := float64(nowUnix())
	entries, oldestAge := s.service.BufferStats(now)
	droppedEntries, droppedSuccess, droppedFailure := s.service.BufferDropped()

	var builder strings.Builder
	writeMetric := func(name, help, kind, value string) {
		fmt.Fprintf(&builder, "# HELP %s %s\n# TYPE %s %s\n%s %s\n\n", name, help, name, kind, name, value)
	}
	writeMetric("smartproxy_active_proxies", "Number of active proxies", "gauge", strconv.Itoa(status.ActiveProxies))
	writeMetric("smartproxy_premium_proxies", "Number of premium proxies", "gauge", strconv.Itoa(status.PremiumProxies))
	writeMetric("smartproxy_sources_total", "Number of configured sources", "gauge", strconv.Itoa(len(s.service.Settings().Sources)))
	fmt.Fprintf(&builder, "# HELP smartproxy_feedback_accepted_total Accepted feedback requests\n# TYPE smartproxy_feedback_accepted_total counter\n")
	fmt.Fprintf(&builder, "smartproxy_feedback_accepted_total{outcome=\"success\"} %d\n", counters.AcceptedSuccess)
	fmt.Fprintf(&builder, "smartproxy_feedback_accepted_total{outcome=\"failure\"} %d\n", counters.AcceptedFailure)
	fmt.Fprintf(&builder, "smartproxy_feedback_accepted_total{outcome=\"unscored\"} %d\n\n", counters.AcceptedUnscored)
	writeMetric("smartproxy_feedback_unmatched_total", "Accepted feedback with no outstanding handout to close", "counter", fmt.Sprintf("%d", counters.Unmatched))
	writeMetric("smartproxy_feedback_duplicate_total", "Feedback reports whose handout id was already reported", "counter", fmt.Sprintf("%d", counters.Duplicate))
	writeMetric("smartproxy_feedback_mismatch_total", "Feedback reports whose handout id named another source or proxy", "counter", fmt.Sprintf("%d", counters.Mismatch))
	writeMetric("smartproxy_feedback_dedup_evictions_total", "Handout ids evicted from dedup memory before their TTL", "counter", fmt.Sprintf("%d", counters.DedupEvictions))
	writeMetric("smartproxy_success_rate_percent", "Current success rate percentage", "gauge", fmt.Sprintf("%.2f", successRate))
	writeMetric("smartproxy_is_validating", "Whether validation is in progress", "gauge", boolMetric(status.IsValidating))
	writeMetric("smartproxy_reserve_proxies", "Number of reserve proxies the router can serve", "gauge", strconv.Itoa(status.ReserveProxies))
	writeMetric("smartproxy_feedback_buffer_entries", "Queued source-minute feedback aggregates", "gauge", strconv.Itoa(entries))
	writeMetric("smartproxy_feedback_buffer_oldest_age_seconds", "Age of the oldest queued feedback aggregate", "gauge", fmt.Sprintf("%.0f", oldestAge))
	writeMetric("smartproxy_feedback_buffer_dropped_entries_total", "Queued source-minute aggregates dropped by the retention bound", "counter", strconv.FormatInt(droppedEntries, 10))
	writeMetric("smartproxy_feedback_buffer_dropped_success_total", "Successful reports dropped with their expired buffer aggregates", "counter", strconv.FormatInt(droppedSuccess, 10))
	writeMetric("smartproxy_feedback_buffer_dropped_failure_total", "Failed reports dropped with their expired buffer aggregates", "counter", strconv.FormatInt(droppedFailure, 10))

	fmt.Fprintf(&builder, "# HELP smartproxy_source_outage_guard_active Whether source reputation updates are paused\n# TYPE smartproxy_source_outage_guard_active gauge\n")
	for _, source := range sortedGuardSources(status.Guards) {
		fmt.Fprintf(&builder, "smartproxy_source_outage_guard_active{source=\"%s\"} %d\n", prometheusLabel(source), boolInt(status.Guards[source].Active))
	}
	fmt.Fprintf(&builder, "\n# HELP smartproxy_source_outage_guard_paused_updates_total Reputation updates paused by source outage guard\n# TYPE smartproxy_source_outage_guard_paused_updates_total counter\n")
	for _, source := range sortedGuardSources(status.Guards) {
		fmt.Fprintf(&builder, "smartproxy_source_outage_guard_paused_updates_total{source=\"%s\"} %d\n", prometheusLabel(source), status.Guards[source].PausedUpdates)
	}
	fmt.Fprintf(&builder, "\n# HELP smartproxy_validation_target_failures_total Validation target failures by class\n# TYPE smartproxy_validation_target_failures_total counter\n")
	failures := s.service.ValidationFailureCounts()
	keys := make([][2]string, 0, len(failures))
	for key := range failures {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for _, key := range keys {
		fmt.Fprintf(&builder, "smartproxy_validation_target_failures_total{target_index=\"%s\",kind=\"%s\"} %d\n",
			prometheusLabel(key[0]), prometheusLabel(key[1]), failures[key])
	}
	fmt.Fprintf(&builder, "\n# HELP smartproxy_backup_duration_seconds Duration of the most recent backup\n# TYPE smartproxy_backup_duration_seconds gauge\nsmartproxy_backup_duration_seconds %.6f\n\n", backupDuration)
	fmt.Fprintf(&builder, "# HELP smartproxy_manager_lock_hold_seconds Manager-lock hold time during the most recent backup snapshot\n# TYPE smartproxy_manager_lock_hold_seconds gauge\nsmartproxy_manager_lock_hold_seconds %.6f\n\n", lockHold)
	fmt.Fprintf(&builder, "# HELP smartproxy_plan_refresh_duration_seconds Duration of the most recent candidate-pool refresh\n# TYPE smartproxy_plan_refresh_duration_seconds gauge\nsmartproxy_plan_refresh_duration_seconds %.6f\n\n", planRefresh)
	fmt.Fprintf(&builder, "# HELP smartproxy_scheduler_pending_jobs Whether a scheduled job is running or has a follow-up pending\n# TYPE smartproxy_scheduler_pending_jobs gauge\n")
	jobNames := make([]string, 0, len(pending))
	for name := range pending {
		jobNames = append(jobNames, name)
	}
	sort.Strings(jobNames)
	for _, name := range jobNames {
		fmt.Fprintf(&builder, "smartproxy_scheduler_pending_jobs{job=\"%s\"} %d\n", prometheusLabel(name), boolInt(pending[name]))
	}
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = writer.Write([]byte(builder.String()))
}

func sortedGuardSources(guards map[string]domain.GuardStatus) []string {
	sources := make([]string, 0, len(guards))
	for source := range guards {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	return sources
}

func prometheusLabel(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func boolMetric(value bool) string {
	return strconv.Itoa(boolInt(value))
}

func nowUnix() int64 {
	return time.Now().Unix()
}
