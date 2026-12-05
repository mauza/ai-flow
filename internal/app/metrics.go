package app

import (
	"context"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

type Metrics struct {
	Runs               store.RunMetrics
	Releases           map[string]ReleaseMetrics
	Holds              map[string]map[string]float64
	RunnableQueued     map[string]int64
	SchedulerHeartbeat int64 // Unix seconds; zero before the first completed pass
}

// Metrics collects persisted metrics from one local SQLite snapshot and reads
// the in-memory scheduler heartbeat.
func (a *App) Metrics(ctx context.Context, cfg *config.Config) (Metrics, error) {
	var m Metrics
	var evidence releaseEvidence
	var queued []*store.Run
	var now int64
	err := a.Store.ReadSnapshot(ctx, func(reader *store.Reader) error {
		now = store.Now()
		var err error
		if m.Runs, err = reader.RunMetrics(ctx); err != nil {
			return err
		}
		var occupied int64
		for _, status := range m.Runs.Statuses {
			if status.Outcome == store.RunRunning || status.Outcome == store.RunWaiting {
				occupied += status.Count
			}
		}
		if occupied < int64(cfg.Env.Runs.MaxConcurrent) {
			queued, err = reader.ListRuns(ctx, store.RunFilter{Statuses: []string{store.RunQueued}, Limit: -1})
			if err != nil {
				return err
			}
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
	// Quota updates can write to SQLite while holding the tracker lock, so
	// check availability after releasing the metrics read transaction.
	m.RunnableQueued = make(map[string]int64)
	for _, run := range queued {
		if cfg.Projects[run.Project] == nil {
			continue
		}
		if a.Quota != nil && run.Resumes == 0 { // resumes skip model admission
			if res, err := engine.PinnedResolved(ctx, &a.Store.Reader, cfg, run); err == nil {
				if issues, _ := resolve.AdmitModels(res, cfg, a.Quota.Unavailable); len(issues) != 0 {
					continue
				}
			}
		}
		m.RunnableQueued[run.Project]++
	}
	m.SchedulerHeartbeat = a.schedulerHeartbeat.Load()
	return m, ctx.Err()
}
