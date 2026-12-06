package api

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

func (s *Server) route(writer http.ResponseWriter, request *http.Request, path string) {
	switch path {
	case "/live":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"status": "live", "serving": true})
	case "/ready":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		readiness := s.service.Ready(request.Context())
		status := http.StatusOK
		if !readiness.Ready {
			status = http.StatusServiceUnavailable
		}
		writeJSON(writer, status, readiness)
	case "/health":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleHealth(writer, request)
	case "/metrics":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleMetrics(writer, request)
	case "/reload-sources":
		if !requireMethod(writer, request, http.MethodPost) {
			return
		}
		details, err := s.service.Reload(request.Context())
		if err != nil {
			s.logger.Error("source reload failed", "error", err)
			writeJSON(writer, http.StatusInternalServerError, map[string]any{
				"status":  "error",
				"message": "An internal error occurred during reload.",
			})
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"status":  "success",
			"message": "Configuration and sources reloaded.",
			"details": details,
		})
	case "/backup-stats":
		if !requireMethod(writer, request, http.MethodPost) {
			return
		}
		result := s.service.Backup(request.Context())
		status := http.StatusOK
		if result["status"] != "success" {
			status = http.StatusInternalServerError
		}
		writeJSON(writer, status, result)
	case "/get-proxy":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleGetProxy(writer, request)
	case "/get-premium-proxy":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleGetPremiumProxy(writer, request)
	case "/feedback":
		if !requireMethod(writer, request, http.MethodPost) {
			return
		}
		s.handleFeedback(writer, request)
	case "/api/sources":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		writeJSON(writer, http.StatusOK, s.service.DashboardSources())
	case "/api/status":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleStatus(writer)
	case "/api/stats/daily":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleDailyStats(writer, request)
	case "/api/stats/timeseries":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleTimeseries(writer, request)
	case "/api/stats/overview":
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.handleOverview(writer, request)
	default:
		if !requireMethod(writer, request, http.MethodGet) {
			return
		}
		s.serveFrontend(writer, request)
	}
}

func requireMethod(writer http.ResponseWriter, request *http.Request, method string) bool {
	if request.Method == method || (method == http.MethodGet && request.Method == http.MethodHead) {
		return true
	}
	allow := method
	if method == http.MethodGet {
		// Flask advertises HEAD alongside GET on a GET route.
		allow = "GET, HEAD"
	}
	writer.Header().Set("Allow", allow)
	writeError(writer, http.StatusMethodNotAllowed, "Method not allowed.")
	return false
}

func (s *Server) handleGetProxy(writer http.ResponseWriter, request *http.Request) {
	source := request.URL.Query().Get("source")
	if source == "" {
		writeError(writer, http.StatusBadRequest, "Query parameter 'source' is required.")
		return
	}
	handout := s.service.Handout(source)
	if handout == nil {
		writeError(writer, http.StatusNotFound, "No available proxy for source '"+source+"' at the moment.")
		return
	}
	protocol := "http"
	if before, _, ok := strings.Cut(handout.Proxy, "://"); ok {
		protocol = before
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"http":       handout.Proxy,
		"https":      handout.Proxy,
		"protocol":   protocol,
		"source":     handout.Source,
		"handout_id": handout.HandoutID,
	})
}

func (s *Server) handleGetPremiumProxy(writer http.ResponseWriter, request *http.Request) {
	handout := s.service.PremiumHandout()
	if handout == nil {
		writeError(writer, http.StatusNotFound, "No premium proxy available at the moment.")
		return
	}
	protocol := "http"
	if before, _, ok := strings.Cut(handout.Proxy, "://"); ok {
		protocol = before
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"http":       handout.Proxy,
		"https":      handout.Proxy,
		"protocol":   protocol,
		"premium":    true,
		"source":     handout.Source,
		"handout_id": handout.HandoutID,
	})
}

func (s *Server) handleHealth(writer http.ResponseWriter, request *http.Request) {
	readiness := s.service.Ready(request.Context())
	status := s.service.Status()
	payload := map[string]any{
		"status":          "degraded",
		"ready":           readiness.Ready,
		"dependencies":    readiness.Dependencies,
		"active_proxies":  status.ActiveProxies,
		"premium_proxies": status.PremiumProxies,
		"sources":         len(s.service.Settings().Sources),
		"is_validating":   status.IsValidating,
		"version":         s.service.Version(),
	}
	code := http.StatusServiceUnavailable
	if readiness.Ready {
		payload["status"] = "healthy"
		code = http.StatusOK
	}
	writeJSON(writer, code, payload)
}

func (s *Server) handleStatus(writer http.ResponseWriter) {
	status := s.service.Status()
	guards := make(map[string]any, len(status.Guards))
	for source, guard := range status.Guards {
		guards[source] = map[string]any{
			"active":         guard.Active,
			"paused_updates": guard.PausedUpdates,
		}
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"version":                  s.service.Version(),
		"active_proxies":           status.ActiveProxies,
		"reserve_proxies":          status.ReserveProxies,
		"premium_proxies":          status.PremiumProxies,
		"is_validating":            status.IsValidating,
		"outage_guards":            guards,
		"unmatched_feedback_total": status.UnmatchedTotal,
	})
}

func (s *Server) handleFeedback(writer http.ResponseWriter, request *http.Request) {
	if !strings.HasPrefix(strings.ToLower(request.Header.Get("Content-Type")), "application/json") {
		writeError(writer, http.StatusBadRequest, "Invalid JSON body.")
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 64*1024)
	body, err := io.ReadAll(request.Body)
	if err != nil {
		writeError(writer, http.StatusBadRequest, "Invalid JSON body.")
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		writeError(writer, http.StatusBadRequest, "Invalid JSON body.")
		return
	}
	source, ok := jsonStringField(fields, "source")
	if !ok || strings.TrimSpace(source) == "" || len(source) > 50 {
		writeError(writer, http.StatusBadRequest, "'source' must be a non-empty string of at most 50 characters.")
		return
	}
	proxy, ok := jsonStringField(fields, "proxy")
	if !ok || strings.TrimSpace(proxy) == "" {
		writeError(writer, http.StatusBadRequest, "'proxy' must be a non-empty string.")
		return
	}
	status, ok := jsonIntField(fields, "status")
	if !ok {
		writeError(writer, http.StatusBadRequest, "Invalid feedback data. 'source', 'proxy', and 'status' (int) are required.")
		return
	}
	var latency *float64
	if raw, present := fields["response_time_ms"]; present && string(raw) != "null" {
		value, ok := jsonNumberValue(raw)
		if !ok || value < 0 || value > float64(s.service.Settings().MaxFeedbackLatencyMS) || math.IsInf(value, 0) || math.IsNaN(value) {
			writeError(writer, http.StatusBadRequest,
				"'response_time_ms' must be a finite, non-negative number of milliseconds no greater than the configured maximum.")
			return
		}
		truncated := math.Trunc(value)
		latency = &truncated
	}
	failureKind := ""
	if raw, present := fields["failure_kind"]; present && string(raw) != "null" {
		value, ok := jsonStringValue(raw)
		if !ok {
			writeError(writer, http.StatusBadRequest, "'failure_kind' must be a string.")
			return
		}
		failureKind = value
	}
	handoutID := ""
	if raw, present := fields["handout_id"]; present && string(raw) != "null" {
		value, ok := jsonStringValue(raw)
		if !ok {
			writeError(writer, http.StatusBadRequest, "'handout_id' must be a string.")
			return
		}
		handoutID = value
	}

	result := s.service.ProcessFeedback(source, proxy, status, latency, failureKind, handoutID)
	switch result.Outcome {
	case domain.FeedbackUnscored:
		writeJSON(writer, http.StatusOK, map[string]any{
			"message": "Feedback received; status not scored.",
			"scored":  false,
			"hint":    "Use 100 (fetched) or 7 (fetched, no data) for success and 4 for failure.",
		})
	case domain.FeedbackDuplicate:
		writeJSON(writer, http.StatusOK, map[string]any{
			"message":   "Feedback already processed.",
			"duplicate": true,
		})
	case domain.FeedbackMismatch:
		writeError(writer, http.StatusBadRequest, "'handout_id' does not name a handout of this source and proxy.")
	default:
		writeJSON(writer, http.StatusOK, map[string]any{"message": "Feedback received."})
	}
}

func jsonStringField(fields map[string]json.RawMessage, key string) (string, bool) {
	raw, present := fields[key]
	if !present {
		return "", false
	}
	return jsonStringValue(raw)
}

func jsonStringValue(raw json.RawMessage) (string, bool) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	return value, true
}

func jsonIntField(fields map[string]json.RawMessage, key string) (int, bool) {
	raw, present := fields[key]
	if !present {
		return 0, false
	}
	text := string(raw)
	if text == "true" || text == "false" || strings.ContainsAny(text, ".eE") {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return 0, false
	}
	return int(value), true
}

func jsonNumberValue(raw json.RawMessage) (float64, bool) {
	text := string(raw)
	if text == "true" || text == "false" || text == "null" || text == "" || text[0] == '"' {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
