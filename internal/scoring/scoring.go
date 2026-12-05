// Package scoring implements the two-speed online reliability estimator and
// its time-based forgiveness.
package scoring

import (
	"math"
	"sort"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
)

// Params are the estimator tunables.
type Params struct {
	Prior       float64
	SlowAlpha   float64
	FastAlpha   float64
	HalfLife    time.Duration
	RecentLimit int
}

// NewStat returns a record at the fixed prior.
func NewStat(p Params) domain.ProxyStat {
	return domain.ProxyStat{
		Score:       100 * p.Prior,
		QualitySlow: p.Prior,
		QualityFast: p.Prior,
	}
}

// AgeTo decays both estimators toward the prior at the target instant. A stat
// that has never been scored has nothing to decay.
func AgeTo(stat *domain.ProxyStat, p Params, now float64) {
	if stat.QualityUpdatedTS == nil {
		return
	}
	updated := *stat.QualityUpdatedTS
	if updated > now {
		updated = now
	}
	elapsed := now - updated
	if elapsed < 0 {
		elapsed = 0
	}
	halfLife := p.HalfLife.Seconds()
	decay := 1.0
	if halfLife > 0 {
		decay = math.Pow(0.5, elapsed/halfLife)
	}
	stat.QualitySlow = p.Prior + (stat.QualitySlow-p.Prior)*decay
	stat.QualityFast = p.Prior + (stat.QualityFast-p.Prior)*decay
	stat.QualitySlow = clamp01(stat.QualitySlow)
	stat.QualityFast = clamp01(stat.QualityFast)
	stat.QualityUpdatedTS = &now
	stat.Score = 100 * math.Min(stat.QualitySlow, stat.QualityFast)
}

// Update applies one outcome after aging to the event time.
func Update(stat *domain.ProxyStat, p Params, success bool, eventTS float64) {
	AgeTo(stat, p, eventTS)
	outcome := 0.0
	if success {
		outcome = 1.0
	}
	stat.QualitySlow = (1-p.SlowAlpha)*stat.QualitySlow + p.SlowAlpha*outcome
	stat.QualityFast = (1-p.FastAlpha)*stat.QualityFast + p.FastAlpha*outcome
	stat.QualityUpdatedTS = &eventTS
	stat.Score = 100 * math.Min(stat.QualitySlow, stat.QualityFast)
}

// Replay rebuilds the estimators from raw results in timestamp order, then
// ages them to now.
func Replay(stat *domain.ProxyStat, p Params, results []domain.Result, now float64) {
	stat.QualitySlow = p.Prior
	stat.QualityFast = p.Prior
	stat.QualityUpdatedTS = nil
	stat.Score = 100 * p.Prior
	ordered := append([]domain.Result(nil), results...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].TS < ordered[j].TS })
	for _, result := range ordered {
		Update(stat, p, result.Success, result.TS)
	}
	AgeTo(stat, p, now)
}

// Refresh ages the stat to now and returns its public score.
func Refresh(stat *domain.ProxyStat, p Params, now float64) float64 {
	AgeTo(stat, p, now)
	return stat.Score
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}
