package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"sigs.k8s.io/yaml"
)

func selfSoakHealth(t *testing.T) []config.HealthQuery {
	t.Helper()
	raw, err := os.ReadFile("../../examples/self-soak/health.yaml")
	must(t, err)
	var p config.Project
	must(t, yaml.UnmarshalStrict(raw, &p))
	if p.Spec.Deploy == nil || len(p.Spec.Deploy.Health) != 2 {
		t.Fatal("operator example must define both self-soak checks")
	}
	for _, check := range p.Spec.Deploy.Health {
		if check.Max != 0 || check.Query == "" || !check.RequireSample {
			t.Fatalf("want a query, max 0, and require_sample: true: %+v", check)
		}
	}
	return p.Spec.Deploy.Health
}

const (
	heartbeatMetric = `ai_flow_scheduler_heartbeat_timestamp_seconds{job="self",instance="target"}`
	backlogMetric   = `ai_flow_dispatchable_work{job="self",instance="target",project="ai-flow"}`
	startsMetric    = `ai_flow_visits_started_total{job="self",instance="target",project="ai-flow"}`
	finishesMetric  = `ai_flow_visits_finished_total{job="self",instance="target",project="ai-flow"}`
	freshTicks      = "0+30x16"
	idleWork        = "0+0x16"
	heldWork        = "1+0x16"
	flatCounter     = "9+0x16"
	movingCounter   = "9+1x16"
)

type soakSamples struct{ heartbeat, backlog, starts, finishes string }

func (s soakSamples) load() string {
	var b strings.Builder
	for _, entry := range [][2]string{
		{heartbeatMetric, s.heartbeat}, {backlogMetric, s.backlog},
		{startsMetric, s.starts}, {finishesMetric, s.finishes},
	} {
		if entry[1] != "" {
			fmt.Fprintf(&b, "  %s %s\n", entry[0], entry[1])
		}
	}
	return b.String()
}

type soakSeriesSet struct {
	storage.SeriesSet
	remaining []storage.Series
	current   storage.Series
}

func (s *soakSeriesSet) Next() bool {
	if len(s.remaining) == 0 {
		return false
	}
	s.current, s.remaining = s.remaining[0], s.remaining[1:]
	return true
}

func (s *soakSeriesSet) At() storage.Series { return s.current }

// Only the sample storage is fake; Prometheus parses and evaluates every query.
func selfSoakEvaluator(t *testing.T, load string) func(context.Context, string, time.Duration) (promql.Vector, error) {
	t.Helper()
	var series []storage.Series
	for _, line := range strings.Split(strings.TrimSpace(load), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		ls, points, err := parser.ParseSeriesDesc(strings.TrimSpace(line))
		must(t, err)
		chunk := chunkenc.NewXORChunk()
		app, err := chunk.Appender()
		must(t, err)
		for i, p := range points {
			if !p.Omitted {
				app.Append(int64(i)*30_000, p.Value)
			}
		}
		series = append(series, &storage.SeriesEntry{Lset: ls, SampleIteratorFn: chunk.Iterator})
	}
	db := &storage.MockQueryable{MockQuerier: &storage.MockQuerier{
		SelectMockFunction: func(sorted bool, _ *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
			var matches []storage.Series
			for _, s := range series {
				ok := true
				for _, m := range matchers {
					ok = ok && m.Matches(s.Labels().Get(m.Name))
				}
				if ok {
					matches = append(matches, s)
				}
			}
			if sorted {
				slices.SortFunc(matches, func(a, b storage.Series) int { return labels.Compare(a.Labels(), b.Labels()) })
			}
			return &soakSeriesSet{SeriesSet: storage.EmptySeriesSet(), remaining: matches}
		},
	}}
	e := promql.NewEngine(promql.EngineOpts{MaxSamples: 10_000, Timeout: 5 * time.Second, LookbackDelta: 5 * time.Minute})
	t.Cleanup(func() { must(t, e.Close()) })
	return func(ctx context.Context, expr string, at time.Duration) (promql.Vector, error) {
		q, err := e.NewInstantQuery(ctx, db, nil, expr, time.Unix(0, 0).Add(at))
		if err != nil {
			return nil, err
		}
		defer q.Close()
		return q.Exec(ctx).Vector()
	}
}

func TestSelfSoakPromQL(t *testing.T) {
	health := selfSoakHealth(t)
	for _, tc := range []struct {
		name    string
		samples soakSamples
		extra   string
		at      time.Duration
		want    [2]float64
	}{
		{name: "idle", samples: soakSamples{freshTicks, idleWork, flatCounter, flatCounter}},
		{name: "just shy of five minutes", samples: soakSamples{"60+0x16", idleWork, "", ""}, at: 5*time.Minute + 59*time.Second},
		{name: "exactly five minutes", samples: soakSamples{"60+0x16", idleWork, "", ""}, want: [2]float64{1, 0}},
		{name: "brief scrape gap", samples: soakSamples{"0 30 60 90 stale", idleWork, "", ""}},
		{name: "expired scrape", samples: soakSamples{"0 30 60 stale", idleWork, "", ""}, want: [2]float64{1, 0}},
		{name: "both selectors missing", want: [2]float64{1, 1}},
		{name: "missing backlog even with progress", samples: soakSamples{freshTicks, "", movingCounter, movingCounter}, want: [2]float64{0, 1}},
		{name: "expired idle sample cannot certify", samples: soakSamples{freshTicks, "0+0x10", flatCounter, flatCounter}, want: [2]float64{0, 1}},
		{name: "queued but not dispatchable", samples: soakSamples{freshTicks, idleWork, flatCounter, flatCounter},
			extra: `ai_flow_runs{job="self",instance="target",project="ai-flow",outcome="queued"} ` + heldWork},
		{name: "backlog younger than window", samples: soakSamples{freshTicks, "0 0 0 1+0x13", flatCounter, flatCounter}},
		{name: "brief drain breaks sustained backlog", samples: soakSamples{freshTicks, "1 1 1 1 1 0 1+0x10", flatCounter, flatCounter}},
		{name: "sustained backlog", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, want: [2]float64{0, 1}},
		{name: "starts advance", samples: soakSamples{freshTicks, heldWork, movingCounter, flatCounter}},
		{name: "finishes advance", samples: soakSamples{freshTicks, heldWork, flatCounter, movingCounter}},
		{name: "expired progress cannot hide a stall", samples: soakSamples{freshTicks, heldWork, "9+1x10", "9+1x10"}, want: [2]float64{0, 1}},
		{name: "reset alone is not progress", samples: soakSamples{freshTicks, heldWork, "9 9 9 9 0+0x12", "9 9 9 9 0+0x12"}, want: [2]float64{0, 1}},
		{name: "progress after reset", samples: soakSamples{freshTicks, heldWork, "9 9 9 9 0+1x12", flatCounter}},
		{name: "both counters missing", samples: soakSamples{freshTicks, heldWork, "", ""}, want: [2]float64{0, 1}},
		{name: "start missing and finish flat", samples: soakSamples{freshTicks, heldWork, "", flatCounter}, want: [2]float64{0, 1}},
		{name: "finish missing but starts advance", samples: soakSamples{freshTicks, heldWork, movingCounter, ""}},
		{name: "heartbeat cannot borrow another target's tick", samples: soakSamples{backlog: idleWork}, extra: `ai_flow_scheduler_heartbeat_timestamp_seconds{job="self",instance="other"} ` + freshTicks + "\n" +
			`ai_flow_scheduler_heartbeat_timestamp_seconds{job="other",instance="target"} ` + freshTicks, want: [2]float64{1, 0}},
		{name: "unrelated backlog cannot implicate idle target", samples: soakSamples{freshTicks, idleWork, flatCounter, flatCounter}, extra: `ai_flow_dispatchable_work{job="self",instance="other",project="ai-flow"} ` + heldWork + "\n" +
			`ai_flow_dispatchable_work{job="self",instance="target",project="other"} ` + heldWork + "\n" +
			`ai_flow_dispatchable_work{job="other",instance="target",project="ai-flow"} ` + heldWork},
		{name: "unrelated progress cannot hide a stall", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, extra: `ai_flow_visits_started_total{job="self",instance="other",project="ai-flow"} ` + movingCounter + "\n" +
			`ai_flow_visits_finished_total{job="self",instance="target",project="other"} ` + movingCounter + "\n" +
			`ai_flow_visits_started_total{job="other",instance="target",project="ai-flow"} ` + movingCounter, want: [2]float64{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := tc.at
			if at == 0 {
				at = 6 * time.Minute
			}
			eval := selfSoakEvaluator(t, tc.samples.load()+tc.extra+"\n")
			for i, check := range health {
				v, err := eval(t.Context(), check.Query, at)
				must(t, err)
				if len(v) != 1 || !v[0].Metric.IsEmpty() || v[0].H != nil || v[0].F != tc.want[i] {
					t.Errorf("%s at %s: want one unlabeled %g, got %v", check.Name, at, tc.want[i], v)
				}
			}
		})
	}
}

// Specialize the checked-in release pipeline for the fake project. Start at
// CI with an open PR; keep the real release actions and their transitions.
func selfSoakReleaseFlow(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../examples/templates/release-pipeline.yaml")
	must(t, err)
	f, err := flow.Parse(raw)
	must(t, err)
	f.Metadata.Name, f.Metadata.Project = "f", "sandbox"
	f.Spec.Repo.Grant = "repo/ai-flow-sandbox"
	f.Spec.Defaults.Runtime = "agent-go"
	f.Spec.Start = "ci"
	for _, n := range f.Spec.Nodes {
		for i, grant := range n.Grants {
			n.Grants[i] = strings.Replace(grant, "repo/template:", "repo/ai-flow-sandbox:", 1)
		}
	}
	f.Spec.Nodes["soak"].With = map[string]any{"duration": "1ms", "sustain": "100ms"}
	raw, err = yaml.Marshal(f)
	must(t, err)
	return string(raw)
}

func TestSelfSoakReleaseRouting(t *testing.T) {
	health := selfSoakHealth(t)
	source := selfSoakReleaseFlow(t)
	for _, tc := range []struct {
		name              string
		samples           soakSamples
		response, outcome string
		inconclusive      string
		rollbackEnd       string
		violated          int
		legacy            bool
	}{
		{name: "zero is healthy", samples: soakSamples{freshTicks, idleWork, flatCounter, flatCounter}, outcome: "healthy"},
		{name: "stale heartbeat dispatches rollback", samples: soakSamples{"60+0x16", idleWork, flatCounter, flatCounter}, outcome: "degraded"},
		{name: "dispatchable stall dispatches rollback", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, outcome: "degraded", violated: 1},
		{name: "missing backlog dispatches rollback", samples: soakSamples{heartbeat: freshTicks}, outcome: "degraded", violated: 1},
		{name: "failed rollback workflow routes to triage", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, outcome: "degraded", violated: 1, rollbackEnd: "failed"},
		{name: "rollback workflow timeout routes to triage", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, outcome: "degraded", violated: 1, rollbackEnd: "timeout"},
		{name: "restoration timeout reports unconfirmed rollback", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, outcome: "degraded", violated: 1, rollbackEnd: "restoration timeout"},
		{name: "unreachable restoration reports without revert", samples: soakSamples{freshTicks, heldWork, flatCounter, flatCounter}, outcome: "degraded", violated: 1, rollbackEnd: "unreachable"},
		{name: "empty vector preserves legacy healthy behavior", response: "empty", outcome: "healthy", legacy: true},
		{name: "empty vector is inconclusive when required", samples: soakSamples{backlog: idleWork}, response: "empty", outcome: "timeout", inconclusive: "no usable sample"},
		{name: "nonfinite sample is inconclusive", response: "nan", outcome: "timeout", inconclusive: "no usable sample"},
		{name: "backend error is inconclusive", response: "error", outcome: "timeout", inconclusive: "backend unavailable"},
		{name: "error between violations breaks the streak", response: "interrupted", samples: soakSamples{"60+0x16", idleWork, flatCounter, flatCounter}, outcome: "degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eval := selfSoakEvaluator(t, tc.samples.load())
			calls := make(map[string]int)
			w := &fakeWorld{state: "clean", mergeable: true, version: "abcdef0123456", secondVersion: "bbccddeeff", appStatus: 200,
				checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
			w.metrics = func(rw http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("query")
				if q != health[0].Query && q != health[1].Query {
					t.Errorf("unexpected health query: %q", q)
					rw.WriteHeader(http.StatusBadRequest)
					return
				}
				calls[q]++
				v := promql.Vector{}
				if tc.response == "nan" {
					fmt.Fprint(rw, `{"status":"success","data":{"resultType":"vector","result":[{"value":[360,"NaN"]}]}}`)
					return
				}
				if tc.response == "error" || (tc.response == "interrupted" && calls[q] == 2) {
					rw.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprint(rw, `{"status":"error","error":"backend unavailable"}`)
					return
				}
				if tc.response != "empty" || (!tc.legacy && q == health[1].Query) {
					var err error
					v, err = eval(r.Context(), q, 6*time.Minute+time.Duration(calls[q]-1)*30*time.Second)
					if err != nil {
						t.Errorf("evaluate %q: %v", q, err)
						rw.WriteHeader(http.StatusInternalServerError)
						return
					}
				}
				json.NewEncoder(rw).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": v}})
			}
			h, id := releaseFlowYAML(t, w, func(d *config.Deploy) {
				d.Versions = append(d.Versions, config.VersionProbe{URL: d.Versions[0].URL, Field: "worker"})
				d.Health = slices.Clone(health)
				if tc.legacy {
					for i := range d.Health {
						d.Health[i].RequireSample = false
					}
				}
				d.Rollback = &config.RollbackSpec{Workflow: "rollback.yml"}
			}, source)
			// Simulate config reversal after admission. This run must still
			// evaluate both exact queries with its original sample policy.
			h.cfg.Projects["sandbox"].Spec.Deploy.Health = nil

			h.e.Tick(h.ctx)
			if v := h.current(id); v.Node != "live" || v.Status != store.VisitRunning {
				t.Fatalf("must merge and wait for the new release: %s", h.path(id))
			}
			w.set(func(w *fakeWorld) { w.version, w.secondVersion = "mergedsha0000001", "mergedsha0000001" })
			h.e.Tick(h.ctx)
			v := h.current(id)
			if v.Node != "soak" || v.Status != store.VisitRunning {
				t.Fatalf("first poll must keep soaking: %s (%+v)", h.path(id), v)
			}
			w.set(func(w *fakeWorld) {
				if len(w.dispatches) != 0 || calls[health[0].Query] != 1 || calls[health[1].Query] != 1 {
					t.Errorf("first poll: queries %v, dispatches %v", calls, w.dispatches)
				}
			})
			time.Sleep(100 * time.Millisecond)
			h.e.Tick(h.ctx)
			if tc.response == "interrupted" {
				if v := h.current(id); v.Node != "soak" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "backend unavailable") {
					t.Fatalf("backend error must break the violation streak: %+v", v)
				}
				h.e.Tick(h.ctx)
				if v := h.current(id); v.Node != "soak" || v.Status != store.VisitRunning {
					t.Fatalf("first violation after the error must not degrade: %+v", v)
				}
				time.Sleep(100 * time.Millisecond)
				h.e.Tick(h.ctx)
			}
			if tc.outcome == "timeout" {
				v = h.current(id)
				if v.Node != "soak" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "inconclusive "+health[0].Name+": "+tc.inconclusive) {
					t.Fatalf("inconclusive result must keep soaking after the nominal duration: %+v", v)
				}
				must(t, h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"deadline": store.Now() - 1}))
				h.e.Tick(h.ctx)
			}
			visits, err := h.st.Visits(h.ctx, id)
			must(t, err)
			var soak *store.Visit
			for _, visit := range visits {
				if visit.Node == "soak" {
					soak = visit
				}
			}
			if soak == nil || soak.Outcome != tc.outcome {
				t.Fatalf("want soak:%s, got %s", tc.outcome, h.path(id))
			}
			if tc.outcome == "healthy" && h.run(id).Status != store.RunSucceeded {
				t.Errorf("healthy soak must finish the release: %s", h.path(id))
			}
			if tc.outcome == "degraded" {
				want := health[tc.violated].Name + ": 1 (max 0)"
				if !strings.Contains(string(soak.Outputs), want) || h.current(id).Node != "rollback" {
					t.Errorf("want named violation %q routed to rollback: %s, outputs %s", want, h.path(id), soak.Outputs)
				}
			}
			if tc.outcome == "timeout" {
				report := h.current(id)
				if report.Node != "soak_unconfirmed_report" || report.Outcome != "done" || h.run(id).Status != store.RunFailed ||
					!strings.Contains(string(report.Outputs), tc.inconclusive) {
					t.Errorf("must report inconclusive health and fail without rollback: %s, outputs %s", h.path(id), report.Outputs)
				}
			}
			if tc.outcome == "degraded" {
				checkSelfSoakRollback(t, h, id, w, tc.rollbackEnd)
			}
			w.set(func(w *fakeWorld) {
				if tc.outcome != "degraded" {
					if len(w.dispatches) != 0 {
						t.Errorf("unexpected rollback dispatch: %v", w.dispatches)
					}
					return
				}
				if len(w.dispatches) != 1 {
					t.Errorf("want one workflow dispatch, got %v", w.dispatches)
					return
				}
				dispatch := w.dispatches[0]
				inputs, _ := dispatch["inputs"].(map[string]any)
				if dispatch["ref"] != "main" || inputs["sha"] != "mergedsha0000001" {
					t.Errorf("rollback targeted the wrong release: %v", dispatch)
				}
			})
		})
	}
}

func checkSelfSoakRollback(t *testing.T, h *harness, id string, w *fakeWorld, end string) {
	t.Helper()
	if end == "timeout" {
		must(t, h.st.UpdateVisit(h.ctx, id, h.current(id).Seq, map[string]any{"deadline": store.Now() - 1}))
		h.e.Tick(h.ctx)
		if got := h.path(id); !strings.HasSuffix(got, "rollback:timeout triage:") {
			t.Fatalf("rollback timeout must route to triage: %s", got)
		}
		return
	}
	conclusion := "success"
	if end == "failed" {
		conclusion = "failure"
	}
	w.set(func(w *fakeWorld) {
		w.rollbackRun = map[string]any{"id": 42, "status": "completed", "conclusion": conclusion, "created_at": time.Now().UTC().Format(time.RFC3339)}
		w.noVersion = end == "unreachable"
	})
	h.e.Tick(h.ctx)
	if end == "failed" {
		if got := h.path(id); !strings.HasSuffix(got, "rollback:failed triage:") {
			t.Fatalf("rollback failure must route to triage: %s", got)
		}
		return
	}
	v := h.current(id)
	if v.Node != "restored" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "pre-merge versions") {
		t.Fatalf("workflow completion must wait for restoration: %s, progress %q", h.path(id), v.Progress)
	}
	if end != "unreachable" {
		w.set(func(w *fakeWorld) { w.version = "abcdef0123456" })
		h.e.Tick(h.ctx)
		v = h.current(id)
		if v.Node != "restored" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "bbccdde") {
			t.Fatalf("restoration must wait for the worker's own baseline: %s, progress %q", h.path(id), v.Progress)
		}
	}
	if end == "restoration timeout" || end == "unreachable" {
		must(t, h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"deadline": store.Now() - 1}))
		h.e.Tick(h.ctx)
		want := "restored:timeout rollback_unconfirmed_report:done"
		if end == "unreachable" {
			want = "restored:unreachable rollback_unreachable_report:done"
		}
		if got := h.path(id); !strings.HasSuffix(got, want) || h.run(id).Status != store.RunFailed {
			t.Fatalf("want unconfirmed restoration to fail via %s: %s", want, got)
		}
		return
	}
	w.set(func(w *fakeWorld) { w.secondVersion = "bbccddeeff" })
	h.e.Tick(h.ctx)
	if got := h.path(id); !strings.HasSuffix(got, "soak:degraded rollback:rolled_back restored:deployed triage:") {
		t.Errorf("confirmed restoration must route to triage: %s", got)
	}
}
