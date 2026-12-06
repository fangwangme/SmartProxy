package api

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

var validIntervals = map[int]bool{1: true, 2: true, 5: true, 15: true, 60: true}

type dailyStats struct {
	TotalRequests int64   `json:"total_requests"`
	TotalSuccess  int64   `json:"total_success"`
	SuccessRate   float64 `json:"success_rate"`
}

type timeseriesPoint struct {
	Time          string   `json:"time"`
	TS            string   `json:"ts"`
	SuccessRate   *float64 `json:"success_rate"`
	TotalRequests int64    `json:"total_requests"`
	SuccessCount  int64    `json:"success_count"`
}

type overviewSource struct {
	Source     string            `json:"source"`
	Daily      dailyStats        `json:"daily"`
	Timeseries []timeseriesPoint `json:"timeseries"`
}

func parseDate(raw string) (time.Time, time.Time, bool) {
	// The v3.3.8 endpoint used datetime.strptime, which accepts unpadded
	// month and day fields as well as the ISO form the dashboard sends.
	start, err := time.ParseInLocation("2006-1-2", raw, time.Local)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	return start, start.AddDate(0, 0, 1), true
}

func parseInterval(raw string) (int, bool) {
	if raw == "" {
		return 5, true
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		// v3.3.8 read this with Flask's `type=int`, which substitutes the
		// default when the conversion fails. Keep that for malformed input;
		// a numeric value outside the set is still a 400.
		return 5, true
	}
	if !validIntervals[value] {
		return 0, false
	}
	return value, true
}

func (s *Server) handleDailyStats(writer http.ResponseWriter, request *http.Request) {
	source := request.URL.Query().Get("source")
	date := request.URL.Query().Get("date")
	if source == "" || date == "" {
		writeError(writer, http.StatusBadRequest, "'source' and 'date' query parameters are required.")
		return
	}
	if len(source) > 50 {
		writeError(writer, http.StatusBadRequest, "'source' is too long.")
		return
	}
	start, end, ok := parseDate(date)
	if !ok {
		writeError(writer, http.StatusBadRequest, "Invalid date format. Use YYYY-MM-DD.")
		return
	}
	s.serveStats(writer, request, start, func() (any, error) {
		success, failure, found, err := s.service.DailyStats(request.Context(), source, start, end)
		if err != nil {
			return nil, err
		}
		if !found {
			return dailyStats{}, nil
		}
		total := success + failure
		rate := 0.0
		if total > 0 {
			rate = round2(float64(success) / float64(total) * 100)
		}
		return dailyStats{TotalRequests: total, TotalSuccess: success, SuccessRate: rate}, nil
	})
}

func (s *Server) handleTimeseries(writer http.ResponseWriter, request *http.Request) {
	source := request.URL.Query().Get("source")
	date := request.URL.Query().Get("date")
	interval, ok := parseInterval(request.URL.Query().Get("interval"))
	if source == "" || date == "" {
		writeError(writer, http.StatusBadRequest, "'source' and 'date' query parameters are required.")
		return
	}
	if !ok {
		writeError(writer, http.StatusBadRequest, "'interval' must be one of [1 2 5 15 60].")
		return
	}
	if len(source) > 50 {
		writeError(writer, http.StatusBadRequest, "'source' is too long.")
		return
	}
	start, end, ok := parseDate(date)
	if !ok {
		writeError(writer, http.StatusBadRequest, "Invalid date format. Use YYYY-MM-DD.")
		return
	}
	s.serveStats(writer, request, start, func() (any, error) {
		rows, err := s.service.TimeseriesStats(request.Context(), source, start, end)
		if err != nil {
			return nil, err
		}
		return aggregateSlots(start, end, interval, rows), nil
	})
}

func (s *Server) handleOverview(writer http.ResponseWriter, request *http.Request) {
	date := request.URL.Query().Get("date")
	interval, ok := parseInterval(request.URL.Query().Get("interval"))
	if date == "" {
		writeError(writer, http.StatusBadRequest, "'date' query parameter is required.")
		return
	}
	if !ok {
		writeError(writer, http.StatusBadRequest, "'interval' must be one of [1 2 5 15 60].")
		return
	}
	start, end, ok := parseDate(date)
	if !ok {
		writeError(writer, http.StatusBadRequest, "Invalid date format. Use YYYY-MM-DD.")
		return
	}
	s.serveStats(writer, request, start, func() (any, error) {
		rows, err := s.service.OverviewStats(request.Context(), start, end)
		if err != nil {
			return nil, err
		}
		bySource := map[string][]domain.MinuteStat{}
		for _, row := range rows {
			bySource[row.Source] = append(bySource[row.Source], row)
		}
		observed := make([]string, 0, len(bySource))
		for source := range bySource {
			observed = append(observed, source)
		}
		sort.Strings(observed)
		if len(observed) == 0 {
			observed = s.service.DashboardSources()
			sort.Strings(observed)
		}
		payload := make([]overviewSource, 0, len(observed))
		for _, source := range observed {
			sourceRows := bySource[source]
			var success, failure int64
			for _, row := range sourceRows {
				success += row.Success
				failure += row.Failure
			}
			total := success + failure
			rate := 0.0
			if total > 0 {
				rate = round2(float64(success) / float64(total) * 100)
			}
			payload = append(payload, overviewSource{
				Source:     source,
				Daily:      dailyStats{TotalRequests: total, TotalSuccess: success, SuccessRate: rate},
				Timeseries: aggregateSlots(start, end, interval, sourceRows),
			})
		}
		return map[string]any{"sources": payload}, nil
	})
}

func aggregateSlots(start, end time.Time, interval int, rows []domain.MinuteStat) []timeseriesPoint {
	step := time.Duration(interval) * time.Minute
	slotCount := int(end.Sub(start) / step)
	if slotCount <= 0 {
		return []timeseriesPoint{}
	}
	type aggregate struct {
		success int64
		failure int64
	}
	buckets := make([]aggregate, slotCount)
	for _, row := range rows {
		index := int(row.Minute.Sub(start) / step)
		if index < 0 || index >= slotCount {
			continue
		}
		buckets[index].success += row.Success
		buckets[index].failure += row.Failure
	}
	points := make([]timeseriesPoint, 0, slotCount)
	for index, bucket := range buckets {
		slotStart := start.Add(time.Duration(index) * step)
		total := bucket.success + bucket.failure
		var rate *float64
		if total > 0 {
			value := round2(float64(bucket.success) / float64(total) * 100)
			rate = &value
		}
		points = append(points, timeseriesPoint{
			Time:          slotStart.Format("15:04"),
			TS:            slotStart.Format(time.RFC3339),
			SuccessRate:   rate,
			TotalRequests: total,
			SuccessCount:  bucket.success,
		})
	}
	return points
}

func writeStatsError(writer http.ResponseWriter) {
	writeJSON(writer, http.StatusServiceUnavailable, map[string]string{
		"status": "error",
		"error":  "Statistics backend unavailable.",
	})
}

func round2(value float64) float64 {
	return math.Round(value*100) / 100
}
