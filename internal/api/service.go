package api

import (
	"context"
	"net"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Settings is the configuration the HTTP layer needs for access control and
// request validation.
type Settings struct {
	Sources              []string
	CORSAllowedOrigins   []string
	AllowedIPs           []net.IP
	TrustProxyHeaders    bool
	TrustedProxyIPs      []net.IP
	MaxFeedbackLatencyMS int64
}

// Service is the application surface the HTTP layer consumes. It is defined
// here, where it is used; the app package implements it.
type Service interface {
	Settings() Settings
	Version() string
	DashboardSources() []string
	Ready(context.Context) domain.Readiness
	Handout(string) *domain.Handout
	PremiumHandout() *domain.Handout
	Backup(context.Context) map[string]any
	Reload(context.Context) (map[string]any, error)
	PendingJobs() map[string]bool
	Status() domain.StatusView
	Counters() domain.FeedbackCounters
	BufferStats(float64) (int, float64)
	BufferDropped() (int64, int64, int64)
	ValidationFailureCounts() map[[2]string]int64
	Durations() (float64, float64, float64)
	ProcessFeedback(string, string, int, *float64, string, string) domain.FeedbackResult
	DailyStats(context.Context, string, time.Time, time.Time) (int64, int64, bool, error)
	TimeseriesStats(context.Context, string, time.Time, time.Time) ([]domain.MinuteStat, error)
	OverviewStats(context.Context, time.Time, time.Time) ([]domain.MinuteStat, error)
}
