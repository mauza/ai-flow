package app

import (
	"context"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/store"
)

type Metrics struct {
	Runs               store.RunMetrics
	Releases           map[string]ReleaseMetrics
	Holds              map[string]map[string]float64
	SchedulerHeartbeat int64 // Unix seconds; zero before the first completed pass
}

// Metrics collects persisted metrics from one local SQLite snapshot and reads
// the in-memory scheduler heartbeat.
func (a *App) Metrics(ctx context.Context, cfg *config.Config) (Metrics, error) {
	var m Metrics
	var evidence releaseEvidence
	var now int64
	err := a.Store.ReadSnapshot(ctx, func(reader *store.Reader) error {
		now = store.Now()
		var err error
		if m.Runs, err = reader.RunMetrics(ctx); err != nil {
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
	m.SchedulerHeartbeat = a.schedulerHeartbeat.Load()
	return m, ctx.Err()
}
