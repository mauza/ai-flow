package app

import (
	"context"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

type Metrics struct {
	Runs     store.RunMetrics
	Releases map[string]ReleaseMetrics
	Holds    map[string]map[string]float64

	SchedulerHeartbeat int64
	DispatchableWork   map[string]int64
}

// Metrics collects SQLite-backed scrape families from one read snapshot.
func (a *App) Metrics(ctx context.Context, cfg *config.Config) (Metrics, error) {
	m := Metrics{SchedulerHeartbeat: a.schedulerHeartbeat.Load()}
	var check resolve.CheckUpstreamQuota
	if a.Quota != nil {
		check = a.Quota.UnavailableSnapshot()
	}
	var evidence releaseEvidence
	var now int64
	err := a.Store.ReadSnapshot(ctx, func(reader *store.Reader) error {
		now = store.Now()
		var err error
		if m.Runs, err = reader.RunMetrics(ctx); err != nil {
			return err
		}
		if m.DispatchableWork, err = engine.DispatchableWork(ctx, reader, cfg, check, m.Runs); err != nil {
			return err
		}
		if evidence, err = a.collectReleaseEvidence(ctx, reader, cfg); err != nil {
			return err
		}
		m.Holds, err = scheduleLimitAges(ctx, reader, cfg, now)
		return err
	})
	if err != nil {
		return Metrics{}, err
	}
	// Correlation needs no database access; release the connection first.
	m.Releases = evidence.aggregate(cfg, now)
	return m, ctx.Err()
}
