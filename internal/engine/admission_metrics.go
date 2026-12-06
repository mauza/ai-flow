package engine

import (
	"context"
	"errors"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

// DispatchableWork counts queued runs eligible for the currently free slots,
// in the same order as a tick. It does not pin snapshots, persist holds or run
// work. The quota check must not acquire the store while the reader is in use.
func DispatchableWork(ctx context.Context, reader *store.Reader, cfg *config.Config, check resolve.CheckUpstreamQuota, runs store.RunMetrics) (map[string]int64, error) {
	counts := map[string]int64{}
	slots := int64(cfg.Env.Runs.MaxConcurrent)
	for _, v := range runs.Statuses {
		if v.Outcome == store.RunRunning || v.Outcome == store.RunWaiting {
			slots -= v.Count
		}
	}
	if slots <= 0 {
		return counts, nil
	}
	queued, err := reader.ListRuns(ctx, store.RunFilter{Statuses: []string{store.RunQueued}, Limit: -1})
	if err != nil {
		return nil, err
	}
	for i := len(queued) - 1; i >= 0 && slots > 0; i-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r := queued[i]
		var res *resolve.Resolved
		if len(r.Snapshot) == 0 {
			// Resolve legacy runs without adopting configuration on a scrape.
			fv, err := reader.GetFlow(ctx, r.FlowName, r.FlowVersion)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			res, err = resolveVersion(fv, cfg)
			if err != nil {
				continue
			}
			res.Base = r.Base
			if resolve.HasErrors(resolve.Validate(res, cfg)) {
				continue
			}
		} else {
			snap, err := decodeSnapshot(r.Snapshot)
			if err != nil || snap.validate(cfg, r.ID) != nil {
				continue
			}
			res = snap.Resolved
		}
		if r.Resumes == 0 {
			if issues, _ := resolve.AdmitModels(res, cfg, check); len(issues) > 0 {
				continue
			}
		}
		counts[r.Project]++
		slots--
	}
	return counts, nil
}
