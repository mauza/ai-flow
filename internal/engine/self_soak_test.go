package engine_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// Exercise the actual monitor-deploy preset, evaluator and persisted snapshot.
// Promtool separately verifies which samples the exact queries produce.
func TestSelfSoakUsesPinnedHealthQueries(t *testing.T) {
	health := selfSoakHealth(t)
	for _, tc := range []struct {
		name, result, outcome, detail string
		check                         int
	}{
		{name: "stale heartbeat", result: `[{"value":[1,"1"]}]`, outcome: "degraded"},
		{name: "queued stall", result: `[{"value":[1,"1"]}]`, outcome: "degraded", check: 1},
		{name: "empty vector", result: `[]`, outcome: "healthy"},
		{name: "backend error", detail: "inconclusive scheduler heartbeat: backend unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				const existing = "existing_error_rate"
				d := &config.Deploy{Health: []config.HealthQuery{{Name: "error rate", Query: existing}}}
				h.cfg.Projects["sandbox"].Spec.Deploy = d
				h.cfg.Env.Metrics.URL = "http://metrics.test"
				const flow = `  start: soak
  nodes:
    soak:
      uses: preset/monitor-deploy
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`
				old := h.queue(flow)
				d.Health = append(d.Health, health...)
				fresh := h.queue(flow)

				// Recreate the engine so it must load the persisted run settings.
				h.e = engine.New(h.cfg, h.st, h.l, hub.New(), nil)
				calls := map[string]int{}
				h.e.HTTP.Transport = ciRoundTripper(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/api/v1/query" {
						return nil, fmt.Errorf("unexpected metrics request: %s", req.URL)
					}
					q := req.URL.Query().Get("query")
					calls[q]++
					resp := httptest.NewRecorder()
					result := `[{"value":[1,"0"]}]`
					if q == health[tc.check].Query {
						result = tc.result
					}
					if result == "" {
						resp.WriteHeader(http.StatusServiceUnavailable)
						fmt.Fprint(resp, `{"status":"error","error":"backend unavailable"}`)
					} else {
						fmt.Fprintf(resp, `{"status":"success","data":{"resultType":"vector","result":%s}}`, result)
					}
					return resp.Result(), nil
				})
				// Isolate the old run's first poll, then let the fresh run soak.
				h.cfg.Env.Runs.MaxConcurrent = 1
				h.e.Tick(h.ctx)
				if calls[existing] != 1 || len(calls) != 1 || h.run(fresh.ID).Status != store.RunQueued {
					t.Fatalf("pre-activation run must query only the existing check: %v", calls)
				}
				must(t, h.e.Cancel(h.ctx, old.ID))
				h.e.Tick(h.ctx)
				if v := h.current(fresh.ID); v.Status != store.VisitRunning {
					t.Fatalf("first poll must not finish the soak: %+v", v)
				}
				time.Sleep(10 * time.Minute)
				h.e.Tick(h.ctx)
				if calls[existing] != 3 || calls[health[0].Query] != 2 || calls[health[1].Query] != 2 || len(calls) != 3 {
					t.Fatalf("post-activation soak must query both new rules and the existing check on every poll: %v", calls)
				}
				v := h.current(fresh.ID)
				if v.Outcome != tc.outcome || (tc.detail != "" && (v.Status != store.VisitRunning || !strings.Contains(v.Progress, tc.detail))) {
					t.Fatalf("want outcome %q and progress %q: %+v", tc.outcome, tc.detail, v)
				}
				if tc.outcome == "degraded" && !strings.Contains(string(v.Outputs), health[tc.check].Name+": 1 (max 0)") {
					t.Fatalf("missing named violation: %s", v.Outputs)
				}
			})
		})
	}
}
