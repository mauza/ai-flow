package runner

import (
	"context"
	"log/slog"
	"time"

	"github.com/mauza/ai-flow/internal/antigravity"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

// directLimit handles a harness failure that talks to its upstream directly
// (antigravity), where the shim never sees the 429. A quota or rate limit in
// the harness's error output is treated like the shim treats one from an
// upstream: reported to the control plane, then the step's on_limit policy
// applies. It reports whether to run the harness again; otherwise it either
// stops the shim (outcome or fail) or does nothing because err is no limit.
func (r *Runner) directLimit(ctx context.Context, shim *Shim, err error, tries map[string]int, waited *time.Duration) bool {
	if err == nil {
		return false
	}
	lim := antigravity.ParseLimit(err.Error())
	kind := flow.LimitRateLimited
	switch {
	case lim.Quota:
		kind = flow.LimitQuotaExhausted
	case !lim.RateLimit:
		return false
	}
	msg := err.Error()
	slog.Info("agent limit", "kind", kind, "reset", lim.ResetIn, "msg", truncate(msg, 200))
	r.reportLimit(kind, msg, lim.ResetIn)

	ol := shim.onLimit(kind)
	action := ol.Action
	// Each action either returns or moves to its `then`; orFail turns a repeated
	// retry/wait into fail, so this bound only guards a policy that slips past.
	for range 4 {
		switch action {
		case flow.ActRetry:
			max := ol.Max
			if max == 0 {
				max = 3
			}
			if tries[kind] < max {
				tries[kind]++
				return shim.sleep(ctx, backoff(ol, tries[kind])) == nil
			}
			action = orFail(ol.Then)
		case flow.ActWait:
			d := lim.ResetIn
			if d <= 0 {
				d = time.Minute
			}
			maxWait := ol.MaxWait.Duration
			if maxWait == 0 {
				maxWait = 30 * time.Minute
			}
			if *waited+d <= maxWait {
				*waited += d
				return shim.sleep(ctx, d) == nil
			}
			action = orFail(ol.Then)
		case flow.ActFallback:
			// Reporting the limit can outlive the visit. Do not select another
			// model if the visit was canceled or stopped in the meantime.
			if ctx.Err() != nil || shim.StopInfo() != nil {
				return false
			}
			if shim.advanceModel() {
				clear(tries)
				return true
			}
			action = orFail(ol.Then)
		case flow.ActOutcome:
			shim.signal(LimitStop{Kind: kind, Action: flow.ActOutcome, Message: msg})
			return false
		default:
			shim.signal(LimitStop{Kind: kind, Action: flow.ActFail, Message: msg})
			return false
		}
	}
	shim.signal(LimitStop{Kind: kind, Action: flow.ActFail, Message: msg})
	return false
}

// reportLimit tells the control plane an upstream limit was hit, so its quota
// tracker holds scheduling and planning for that upstream. Best effort.
func (r *Runner) reportLimit(kind, msg string, resetIn time.Duration) {
	if r.b == nil || r.podURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.post(ctx, "/v1/limit", protocol.LimitReport{
		Kind: kind, Message: truncate(msg, 300), ResetAfterSeconds: int64(resetIn.Seconds()),
	}, nil); err != nil {
		slog.Warn("report limit", "err", err)
	}
}
