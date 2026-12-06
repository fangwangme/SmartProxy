package app

import (
	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/fangwangme/SmartProxy/internal/routing"
	"github.com/fangwangme/SmartProxy/internal/state"
)

// buildSnapshot is the state store's routing builder: it turns the read-only
// view into the immutable pools and premium list handouts read.
func buildSnapshot(view state.View) domain.Snapshot {
	pools := make(map[string]domain.CandidateDraw, len(view.Params.PredefinedSources))
	for _, source := range view.Params.PredefinedSources {
		stats := view.Stats[source]
		// Only the tiered strategy reads the reporting tier.
		var topTier map[string]struct{}
		if view.Params.Shape.SelectionStrategy == "tiered" {
			topTier = routing.TopTier(stats, view.Active, view.Params.Baseline, view.Params.MaxPoolSize, view.Params.TopTierSize, view.Params.Shape.AllowsSocks(source))
		}
		pools[source] = routing.BuildPool(source, stats, view.Active, view.Reserve, topTier,
			view.Params.Baseline, view.Params.Shape)
	}
	active := make(map[string]struct{}, len(view.Active))
	for proxy := range view.Active {
		active[proxy] = struct{}{}
	}
	return domain.Snapshot{
		Pools:   pools,
		Premium: routing.BuildPremiumList(view.Stats, view.Active, view.Params.PremiumMinUsage, view.Params.Baseline, view.Params.PremiumPoolSize, view.Params.Shape),
		Active:  active,
		Reserve: append([]string(nil), view.Reserve...),
	}
}

// logPools records each source's published pool shape.
func (a *App) logPools(message string, snapshot domain.Snapshot) {
	for _, source := range a.Config().Sources.Predefined {
		draw := snapshot.Pools[source]
		a.logger.Info(message,
			"source", source, "visible", len(snapshot.Active)+len(snapshot.Reserve),
			"ranked", len(draw.Ranked), "exploring", len(draw.Exploring), "top_score", draw.TopScore)
	}
}
