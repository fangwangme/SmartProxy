package domain

import "time"

// Handout is one served proxy.
type Handout struct {
	Proxy     string
	Source    string
	HandoutID string
}

// Readiness is the /ready and /health dependency view.
type Readiness struct {
	Ready                   bool            `json:"ready"`
	Status                  string          `json:"status"`
	Dependencies            map[string]bool `json:"dependencies"`
	UsableProxies           int             `json:"usable_proxies"`
	MinimumUsableProxies    int             `json:"minimum_usable_proxies"`
	ActiveProxies           int             `json:"active_proxies"`
	ValidationQuorumHealthy bool            `json:"validation_quorum_healthy"`
}

// StatusView is the data behind GET /api/status.
type StatusView struct {
	ActiveProxies  int
	ReserveProxies int
	PremiumProxies int
	IsValidating   bool
	Guards         map[string]GuardStatus
	UnmatchedTotal int64
}

// FeedbackCounters is one snapshot of the public feedback counters.
type FeedbackCounters struct {
	AcceptedSuccess  int64
	AcceptedFailure  int64
	AcceptedUnscored int64
	Unmatched        int64
	Duplicate        int64
	Mismatch         int64
	DedupEvictions   int64
}

// FeedbackOutcome is what the HTTP layer reports to the client.
type FeedbackOutcome int

const (
	// FeedbackAccepted means the report was scored.
	FeedbackAccepted FeedbackOutcome = iota
	// FeedbackUnscored means the status is outside the protocol.
	FeedbackUnscored
	// FeedbackDuplicate means this handout id was already reported.
	FeedbackDuplicate
	// FeedbackMismatch means the handout id names another source or proxy.
	FeedbackMismatch
)

// FeedbackResult is the outcome of one report.
type FeedbackResult struct {
	Outcome FeedbackOutcome
}

// MinuteStat is one stored source-minute row read for the dashboard.
type MinuteStat struct {
	Minute  time.Time
	Source  string
	Success int64
	Failure int64
}
