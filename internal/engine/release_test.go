package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// fakeWorld stands in for GitHub, the deployed app and VictoriaMetrics.
type fakeWorld struct {
	mu            sync.Mutex
	mergeable     any    // nil, true or false
	state         string // mergeable_state
	merged        bool
	merges        int
	merged8       bool             // a second PR, for two runs releasing at once
	mainCI        []map[string]any // check runs on the merge commit (the release build)
	behind        int              // commits on main the PR head does not contain
	checks        []map[string]any // check runs
	headMessage   string
	checkRefs     []string
	checksError   int
	secondVersion string
	version       string
	metric        string // value returned by every PromQL query; "" = query error
	appStatus     int
	down          bool             // every GitHub/metrics/app request fails with 502
	noVersion     bool             // the version endpoint drops the connection (no HTTP answer)
	files         []map[string]any // the PR's changed files
	page          string           // body of the probed page
	prHead        string           // PR #7 head when it moved after CI ("" = headsha)

	dispatches  []map[string]any // rollback workflow dispatch bodies
	rollbackRun map[string]any   // the dispatched run, once GitHub lists it
	loseReply   bool             // accept the next dispatch but answer 502
}

func (w *fakeWorld) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		p := r.URL.Path
		reply := func(v any) { json.NewEncoder(rw).Encode(v) }
		if w.down {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		switch {
		case p == "/repos/your-org/ai-flow-sandbox/pulls/7" && r.Method == "GET":
			head := "headsha"
			if w.prHead != "" {
				head = w.prHead
			}
			reply(map[string]any{"number": 7, "state": "open", "merged": w.merged, "mergeable": w.mergeable, "mergeable_state": w.state,
				"merge_commit_sha": "mergedsha0000001", "head": map[string]any{"sha": head}})
		case p == "/repos/your-org/ai-flow-sandbox/pulls/7/files":
			reply(append([]map[string]any{}, w.files...))
		case p == "/repos/your-org/ai-flow-sandbox/pulls/7/merge" && r.Method == "PUT":
			w.merges++
			w.merged = true
			reply(map[string]any{"sha": "mergedsha0000001", "merged": true})
		case p == "/repos/your-org/ai-flow-sandbox/pulls/8" && r.Method == "GET":
			reply(map[string]any{"number": 8, "state": "open", "merged": w.merged8, "mergeable": true, "mergeable_state": "clean",
				"merge_commit_sha": "mergedsha0000008", "head": map[string]any{"sha": "headsha"}})
		case p == "/repos/your-org/ai-flow-sandbox/pulls/8/merge" && r.Method == "PUT":
			w.merged8 = true
			reply(map[string]any{"sha": "mergedsha0000008", "merged": true})
		case p == "/repos/your-org/ai-flow-sandbox/commits/mergedsha0000008":
			reply(map[string]any{"sha": "mergedsha0000008", "parents": []any{map[string]any{"sha": "mergedsha0000001"}, map[string]any{"sha": "headsha"}}})
		case p == "/repos/your-org/ai-flow-sandbox/commits/mergedsha0000001":
			reply(map[string]any{"sha": "mergedsha0000001", "parents": []any{map[string]any{"sha": "oldsha0000000"}, map[string]any{"sha": "headsha"}}})
		case p == "/repos/your-org/ai-flow-sandbox/actions/workflows/rollback.yml/dispatches" && r.Method == "POST":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			w.dispatches = append(w.dispatches, body)
			if w.loseReply {
				w.loseReply = false
				rw.WriteHeader(http.StatusBadGateway)
				return
			}
			rw.WriteHeader(204)
		case p == "/repos/your-org/ai-flow-sandbox/actions/workflows/rollback.yml/runs":
			runs := []any{map[string]any{"id": 1, "status": "completed", "conclusion": "success", "created_at": "2020-01-01T00:00:00Z"}}
			if w.rollbackRun != nil {
				runs = append(runs, w.rollbackRun)
			}
			reply(map[string]any{"workflow_runs": runs})
		case p == "/repos/your-org/ai-flow-sandbox/actions/runs/42":
			reply(w.rollbackRun)
		case strings.HasPrefix(p, "/repos/your-org/ai-flow-sandbox/branches/"):
			reply(map[string]any{"commit": map[string]any{"sha": "headsha"}})
		case p == "/repos/your-org/ai-flow-sandbox/actions/jobs/77/logs":
			io.WriteString(rw, "2026-10-31T21:27:20.07Z ok 75 - claims bind the owner\n2026-10-31T21:27:22.86Z not ok 285 - Signal Breach campaign win: saved result reopens\n2026-10-31T21:27:22.86Z   error: \"Cannot read properties of undefined (reading 'lastResult')\"\n2026-10-31T21:27:23.80Z # fail 1\n")
		case p == "/repos/your-org/ai-flow-sandbox/commits/mergedsha0000001/check-runs" && w.mainCI != nil:
			reply(map[string]any{"check_runs": w.mainCI})
		case strings.HasPrefix(p, "/repos/your-org/ai-flow-sandbox/compare/main..."):
			reply(map[string]any{"behind_by": w.behind})
		case p == "/repos/your-org/ai-flow-sandbox/commits/headsha":
			reply(map[string]any{"sha": "headsha", "commit": map[string]any{"message": w.headMessage}})
		case p == "/repos/your-org/ai-flow-sandbox/commits/topic/ci":
			if !strings.HasSuffix(r.URL.EscapedPath(), "/topic%2Fci") {
				t.Errorf("named ref was not escaped: %s", r.URL.EscapedPath())
			}
			reply(map[string]any{"sha": "headsha"})
		case strings.HasSuffix(p, "/check-runs"):
			w.checkRefs = append(w.checkRefs, strings.TrimSuffix(strings.TrimPrefix(p, "/repos/your-org/ai-flow-sandbox/commits/"), "/check-runs"))
			if w.checksError != 0 {
				rw.WriteHeader(w.checksError)
				return
			}
			reply(map[string]any{"check_runs": w.checks})
		case strings.HasSuffix(p, "/status"):
			reply(map[string]any{"statuses": []any{}})
		case p == "/version" && w.noVersion:
			conn, _, err := rw.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		case p == "/version":
			reply(map[string]any{"commit": w.version, "worker": w.secondVersion})
		case p == "/app":
			rw.WriteHeader(w.appStatus)
		case p == "/page":
			io.WriteString(rw, w.page)
		case p == "/api/v1/query":
			if w.metric == "" {
				reply(map[string]any{"status": "error", "error": "vmsingle unavailable"})
				return
			}
			reply(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector",
				"result": []any{map[string]any{"value": []any{1.0, w.metric}}}}})
		default:
			t.Errorf("unexpected %s %s", r.Method, p)
			rw.WriteHeader(404)
		}
	})
}

func (w *fakeWorld) set(f func(*fakeWorld)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f(w)
}

func releaseHarness(t *testing.T, w *fakeWorld, soak string) (*harness, string) {
	t.Helper()
	return releaseFlow(t, w, nil, `    ship:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: $fail }
    soak:
      type: action
      action: check_health
      with: { duration: `+soak+` }
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`)
}

// releaseFlow runs a flow that starts with a passing-CI gate (ci → ship) and
// continues with the given nodes, against the fake world.
func releaseFlow(t *testing.T, w *fakeWorld, deploy func(*config.Deploy), nodes string) (*harness, string) {
	t.Helper()
	srv := httptest.NewServer(w.handler(t))
	t.Cleanup(srv.Close)
	h := newHarness(t)
	h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New(srv.URL, "t"))
	h.e.OrphanGrace, h.e.PollInterval, h.e.HealthSustain = 0, 0, 0
	h.cfg.Env.Metrics.URL = srv.URL
	h.cfg.Projects["sandbox"].Spec.Deploy = &config.Deploy{
		Branch: "main", URL: srv.URL + "/app",
		Versions: []config.VersionProbe{{URL: srv.URL + "/version", Field: "commit"}},
		Health:   []config.HealthQuery{{Name: "5xx rate", Query: `sum(rate(x[5m]))`, Max: 0.05}},
	}
	if deploy != nil {
		deploy(h.cfg.Projects["sandbox"].Spec.Deploy)
	}
	if _, err := h.st.SaveFlow(h.ctx, &store.FlowVersion{Name: "f", Project: "sandbox", YAML: header + `  start: ci
  nodes:
    ci:
      type: action
      action: wait_for_checks
      with: { settle: 1m }
      next: { passed: ship, failed: $fail, none: $fail, timeout: $fail }
` + nodes}); err != nil {
		t.Fatal(err)
	}
	r, err := h.e.CreateRun(h.ctx, "f", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	// The PR is opened before CI in a real flow; attach it before the first tick.
	if err := h.st.UpdateRun(h.ctx, r.ID, map[string]any{"pr_url": "https://github.com/mauza/ai-flow-sandbox/pull/7"}); err != nil {
		t.Fatal(err)
	}
	return h, r.ID
}

func (h *harness) current(id string) *store.Visit {
	h.t.Helper()
	v, err := h.st.LastVisit(h.ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return v
}

func TestReleasePipelineShipsAHealthyDeploy(t *testing.T) {
	w := &fakeWorld{state: "clean", version: "oldsha0000000", metric: "0", appStatus: 200,
		checks: []map[string]any{{"name": "test", "status": "in_progress"}}}
	h, id := releaseHarness(t, w, "300ms")

	h.e.Tick(h.ctx)
	if v := h.current(id); v.Node != "ci" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "0/1 checks finished") {
		t.Fatalf("ci should wait: %+v", v)
	}
	w.set(func(w *fakeWorld) { w.checks[0]["status"], w.checks[0]["conclusion"] = "completed", "success" })
	h.e.Tick(h.ctx) // ci passes → ship: GitHub still computing mergeability
	if v := h.current(id); v.Node != "ship" || v.Status != store.VisitRunning {
		t.Fatalf("ship should wait for mergeability: %+v", v)
	}
	w.set(func(w *fakeWorld) { w.mergeable = true })
	h.e.Tick(h.ctx) // merged → live waits for the new version
	if v := h.current(id); v.Node != "live" || !strings.Contains(v.Progress, "reports oldsha0") {
		t.Fatalf("live should wait for mergeds: %+v (%s)", v, h.path(id))
	}
	w.set(func(w *fakeWorld) { w.version = "MERGEDSHA0000001" })
	h.e.Tick(h.ctx) // deployed → soak starts
	if v := h.current(id); v.Node != "soak" || !strings.Contains(v.Progress, "Soaking 0s/300ms: all checks ok") {
		t.Fatalf("soak progress must start at zero: %+v", v)
	}
	h.e.Tick(h.ctx)
	time.Sleep(350 * time.Millisecond)
	h.e.Tick(h.ctx)
	r := h.run(id)
	if r.Status != store.RunSucceeded {
		t.Fatalf("want success, got %s: %s (%s)", r.Status, r.Error, h.path(id))
	}
	if w.merges != 1 {
		t.Errorf("merged %d times", w.merges)
	}
	vs, _ := h.st.Visits(h.ctx, id)
	var merge struct{ SHA string }
	json.Unmarshal(vs[1].Outputs, &merge)
	if merge.SHA != "mergedsha0000001" {
		t.Errorf("merge outputs %s", vs[1].Outputs)
	}
}

func TestReleasePipelineDegradesOnSustainedViolation(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.5", appStatus: 200,
		checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
	h, id := releaseHarness(t, w, "1h")
	for i := 0; i < 6 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	r := h.run(id)
	if r.Status != store.RunFailed || !strings.Contains(h.path(id), "soak:degraded") {
		t.Fatalf("want degraded, got %s: %s (%s)", r.Status, r.Error, h.path(id))
	}
	v := h.current(id)
	if !strings.Contains(string(v.Outputs), `5xx rate: 0.5 (max 0.05)`) {
		t.Errorf("violations: %s", v.Outputs)
	}
}

func TestHealthQueryErrorsAreInconclusiveNotDegraded(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "", appStatus: 200,
		checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
	h, id := releaseHarness(t, w, "1ms")
	for i := 0; i < 8; i++ {
		h.e.Tick(h.ctx)
	}
	v := h.current(id)
	if v.Node != "soak" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "inconclusive 5xx rate: vmsingle unavailable") {
		t.Fatalf("a metrics outage must keep soaking, not judge: %+v (%s)", v, h.path(id))
	}
	h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"deadline": store.Now() - 1})
	h.e.Tick(h.ctx)
	if !strings.HasSuffix(h.path(id), "soak:timeout") {
		t.Fatalf("an unconfirmable soak times out: %s", h.path(id))
	}
}

func TestMergeOutcomesAndCIOutcomes(t *testing.T) {
	for _, c := range []struct {
		name  string
		world *fakeWorld
		want  string
	}{
		{"conflict", &fakeWorld{mergeable: false, state: "dirty", checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}, "ship:conflict"},
		{"behind main", &fakeWorld{mergeable: true, state: "clean", behind: 2, checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}, "ship:conflict"},
		{"blocked", &fakeWorld{mergeable: true, state: "blocked", checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}, "ship:blocked"},
		{"ci failed", &fakeWorld{checks: []map[string]any{{"name": "lint", "status": "completed", "conclusion": "failure"}, {"name": "t", "status": "completed", "conclusion": "success"}}}, "ci:failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, id := releaseHarness(t, c.world, "1h")
			for i := 0; i < 4 && !store.RunDone(h.run(id).Status); i++ {
				h.e.Tick(h.ctx)
			}
			if got := h.path(id); !strings.HasSuffix(got, c.want) {
				t.Fatalf("path %s, want ...%s", got, c.want)
			}
			if c.name == "ci failed" && !strings.Contains(string(h.current(id).Outputs), `"failed":["lint"]`) {
				t.Errorf("outputs %s", h.current(id).Outputs)
			}
		})
	}
}

func TestNoCIReportedWithinSettleIsNone(t *testing.T) {
	w := &fakeWorld{}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	if v.Status != store.VisitRunning {
		t.Fatalf("%+v", v)
	}
	// Expire settle, but not the CI polling budget.
	must(t, h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"started_at": store.Now() - (2 * time.Minute).Milliseconds()}))
	h.e.Tick(h.ctx)
	if got := h.path(id); got != "ci:none" {
		t.Fatalf("path %s", got)
	}
	if !strings.Contains(h.current(id).Summary, fmt.Sprintf("No CI reported on %s", "headsha")) {
		t.Errorf("summary %q", h.current(id).Summary)
	}
}

func TestEmptyCIReportsDistinctNoChecksReason(t *testing.T) {
	// A clean, mergeable PR has neither check runs nor commit statuses.
	h, id := releaseHarness(t, &fakeWorld{state: "clean", mergeable: true}, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	if v.Node != "ci" || v.Status != store.VisitRunning {
		t.Fatalf("clean head must wait for registration: %+v", v)
	}
	// Expire settle without a wall-clock sleep.
	must(t, h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"started_at": store.Now() - (2 * time.Minute).Milliseconds()}))
	h.e.Tick(h.ctx)
	v = h.current(id)
	var outputs struct{ Ref, Reason string }
	must(t, json.Unmarshal(v.Outputs, &outputs))
	if v.Node != "ci" || v.Status != store.VisitSucceeded || outputs.Ref != "headsha" {
		t.Fatalf("expected a completed CI poll on headsha: visit=%+v outputs=%s", v, v.Outputs)
	}
	if v.Outcome != "none" || outputs.Reason != "GitHub reported no checks or commit statuses within 1m" {
		t.Errorf("want the existing none outcome with an observed reason; got outcome=%q summary=%q outputs=%s", v.Outcome, v.Summary, v.Outputs)
	}
}

func TestMarkedHeadReportsSkipWithoutWaitingForSettle(t *testing.T) {
	h, id := releaseHarness(t, &fakeWorld{mergeable: true, headMessage: "subject\n\nDetails [no ci]"}, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	var outputs struct{ Ref, Reason string }
	must(t, json.Unmarshal(v.Outputs, &outputs))
	if v.Outcome != "none" || outputs.Ref != "headsha" || !strings.Contains(outputs.Reason, "[no ci]") {
		t.Fatalf("want immediate none with the observed marker: %+v outputs=%s", v, v.Outputs)
	}
}

func TestCIRegistrationDuringSettle(t *testing.T) {
	h := newHarness(t)
	r := h.queue(`  start: ci
  nodes:
    ci:
      type: action
      action: wait_for_checks
      with: { settle: 1h }
      next: { passed: $success, failed: $fail, none: $fail, timeout: $fail }
`)
	id := r.ID
	var mu sync.Mutex
	var polls, statuses, messages, branches int
	const commits = "/repos/your-org/ai-flow-sandbox/commits/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/repos/your-org/ai-flow-sandbox/branches/" + r.Branch:
			branches++
			head := "headsha"
			if branches > 1 {
				head = "movedsha"
			}
			fmt.Fprintf(w, `{"commit":{"sha":%q}}`, head)
		case commits + "headsha/check-runs":
			polls++
			switch polls {
			case 1:
				fmt.Fprint(w, `{"check_runs":[]}`)
			case 2:
				fmt.Fprint(w, `{"check_runs":[{"name":"test","status":"in_progress"}]}`)
			default:
				fmt.Fprint(w, `{"check_runs":[{"name":"test","status":"completed","conclusion":"success"}]}`)
			}
		case commits + "headsha/status":
			statuses++
			fmt.Fprint(w, `{"statuses":[]}`)
		case commits + "headsha":
			messages++
			fmt.Fprint(w, `{"sha":"headsha","commit":{"message":"normal subject\n\nDocs describe skip-checks: true, not a trailer."}}`)
		default:
			t.Errorf("unexpected REST poll: %s %s", req.Method, req.URL)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	startEngine := func() {
		h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New(srv.URL, ""))
		h.e.PollInterval = 0
	}
	startEngine()
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Status != store.VisitRunning || !strings.Contains(v.Progress, "Waiting for CI to report") {
		t.Fatalf("waiting for registration: %+v", v)
	}
	startEngine() // Resolve the branch only once, even across restart.
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Status != store.VisitRunning || !strings.Contains(v.Progress, "0/1 checks finished") {
		t.Fatalf("waiting for registered check: %+v", v)
	}
	h.e.Tick(h.ctx)
	v := h.current(id)
	if v.Outcome != "passed" || !strings.Contains(string(v.Outputs), `"ref":"headsha"`) {
		t.Fatalf("delayed CI should pass on original SHA: %s, outputs %s", h.path(id), v.Outputs)
	}
	mu.Lock()
	defer mu.Unlock()
	if branches != 1 || messages != 1 || polls != 3 || statuses != 3 {
		t.Errorf("REST calls: branch=%d messages=%d checks=%d statuses=%d", branches, messages, polls, statuses)
	}
}

type ciPollTransport func(*http.Request) (*http.Response, error)

func (f ciPollTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCIUnchangedPendingPollsTimeOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t)
		r := h.queue(`  start: ci
  nodes:
    ci:
      type: action
      action: wait_for_checks
      next: { passed: $success, failed: $fail, none: $fail, timeout: $fail }
`)
		const commits = "/repos/your-org/ai-flow-sandbox/commits/headsha"
		var checks, statuses int
		// Keep HTTP in-process so the fake clock can advance without socket I/O.
		original := http.DefaultTransport
		defer func() { http.DefaultTransport = original }()
		http.DefaultTransport = ciPollTransport(func(req *http.Request) (*http.Response, error) {
			var body string
			switch req.URL.Path {
			case "/repos/your-org/ai-flow-sandbox/branches/" + r.Branch:
				body = `{"commit":{"sha":"headsha"}}`
			case commits + "/check-runs":
				checks++
				body = `{"check_runs":[{"name":"test","status":"in_progress"}]}`
			case commits + "/status":
				statuses++
				body = `{"statuses":[]}`
			default:
				t.Errorf("unexpected GitHub inspection: %s %s", req.Method, req.URL)
				return nil, fmt.Errorf("unexpected GitHub URL: %s", req.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New("https://github.test", ""))

		// Drive ticks at the normal poll cadence up to the 10-minute cap.
		const cadence, bound = 15 * time.Second, 10 * time.Minute
		h.e.Tick(h.ctx)
		time.Sleep(cadence - time.Second)
		h.e.Tick(h.ctx)
		if checks != 1 || statuses != 1 {
			t.Fatalf("polled before the 15s interval: checks=%d statuses=%d", checks, statuses)
		}
		time.Sleep(time.Second)
		h.e.Tick(h.ctx)
		if v := h.current(r.ID); v.Status != store.VisitRunning || v.Outcome != "" ||
			!strings.Contains(v.Progress, "0/1 checks finished") || checks != 2 || statuses != 2 {
			t.Fatalf("expected two unchanged pending polls: status=%s outcome=%q progress=%q checks=%d statuses=%d",
				v.Status, v.Outcome, v.Progress, checks, statuses)
		}
		for elapsed := 2 * cadence; elapsed < bound && h.current(r.ID).Outcome == ""; elapsed += cadence {
			time.Sleep(cadence)
			h.e.Tick(h.ctx)
		}

		// Simulate upgrading an engine that persisted the old, longer deadline.
		v := h.current(r.ID)
		if v.Status != store.VisitRunning || v.Deadline != v.StartedAt+bound.Milliseconds() {
			t.Fatalf("expected a running visit with the original deadline: %+v", v)
		}
		must(t, h.st.UpdateVisit(h.ctx, r.ID, v.Seq, map[string]any{"deadline": v.StartedAt + (45 * time.Minute).Milliseconds()}))
		h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New("https://github.test", ""))
		beforeChecks, beforeStatuses := checks, statuses
		time.Sleep(cadence)
		h.e.Tick(h.ctx)
		if v := h.current(r.ID); v.Outcome != "timeout" {
			t.Errorf("unchanged pending CI after %s: want outcome timeout, got %q (status=%s progress=%q; %d check polls)",
				bound, v.Outcome, v.Status, v.Progress, checks)
		}
		time.Sleep(cadence)
		h.e.Tick(h.ctx)
		if checks != beforeChecks || statuses != beforeStatuses {
			t.Errorf("CI must not inspect GitHub at or after the polling bound: check-runs %d -> %d, statuses %d -> %d",
				beforeChecks, checks, beforeStatuses, statuses)
		}
	})
}

func TestCIInFlightPollDeadlineAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cancelTick bool
		want       string
	}{
		{name: "visit deadline", want: "timeout"},
		{name: "tick canceled", cancelTick: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t)
				r := h.queue(`  start: ci
  nodes:
    ci:
      type: action
      action: wait_for_checks
      timeout: 5s
      next: { passed: $success, failed: $fail, none: $fail, timeout: $fail }
`)
				ctx, cancel := context.WithCancel(h.ctx)
				defer cancel()
				original := http.DefaultTransport
				defer func() { http.DefaultTransport = original }()
				var inspected bool
				http.DefaultTransport = ciPollTransport(func(req *http.Request) (*http.Response, error) {
					var body string
					switch req.URL.Path {
					case "/repos/your-org/ai-flow-sandbox/branches/" + r.Branch:
						body = `{"commit":{"sha":"headsha"}}`
					case "/repos/your-org/ai-flow-sandbox/commits/headsha/check-runs":
						body = `{"check_runs":[{"name":"test","status":"completed","conclusion":"success"}]}`
					case "/repos/your-org/ai-flow-sandbox/commits/headsha/status":
						inspected = true
						if tc.cancelTick {
							cancel()
						}
						<-req.Context().Done()
						// A response arriving at the bound must not produce a pass.
						body = `{"statuses":[]}`
					default:
						t.Errorf("unexpected GitHub inspection: %s %s", req.Method, req.URL)
						return nil, fmt.Errorf("unexpected GitHub URL: %s", req.URL)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New("https://github.test", ""))
				started := time.Now()
				h.e.Tick(ctx)
				v := h.current(r.ID)
				if !inspected || v.Outcome != tc.want || time.Since(started) > 5*time.Second {
					t.Fatalf("inspection=%v elapsed=%s outcome=%q, want %q within 5s", inspected, time.Since(started), v.Outcome, tc.want)
				}
				if tc.cancelTick {
					must(t, h.e.Cancel(h.ctx, r.ID))
					if run := h.run(r.ID); run.Status != store.RunCanceled {
						t.Fatalf("want canceled run, got %s", run.Status)
					}
				}
			})
		})
	}
}

func TestCIAPIErrorDoesNotBecomeSkipOrNoChecks(t *testing.T) {
	w := &fakeWorld{checksError: http.StatusBadGateway, headMessage: "[skip ci]"}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	if v.Status != store.VisitRunning || v.Outcome != "" {
		t.Fatalf("an API error should remain retryable: %+v", v)
	}
	must(t, h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"deadline": store.Now() - 1}))
	h.e.Tick(h.ctx)
	if got := h.path(id); got != "ci:timeout" {
		t.Fatalf("a persistent API error should time out, got %s", got)
	}
}

// GitHub runs no PR workflows on a conflicting PR: report the conflict on the
// failed route at once instead of "none" after settle.
func TestConflictingPRFailsCIWithAReason(t *testing.T) {
	w := &fakeWorld{mergeable: false, state: "dirty"}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	if got := h.path(id); got != "ci:failed" {
		t.Fatalf("path %s", got)
	}
	v := h.current(id)
	if !strings.Contains(v.Summary, "#7 conflicts with main") || !strings.Contains(string(v.Outputs), `"failed":["merge conflict with main"]`) {
		t.Errorf("summary %q outputs %s", v.Summary, v.Outputs)
	}
}

// Two runs of one project never verify releases at the same time: the second
// merge waits until the first run's release is done.
func TestReleasesToOneProjectAreSerialized(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0", appStatus: 200,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
	h, a := releaseHarness(t, w, "1h")
	second, err := h.e.CreateRun(h.ctx, "f", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	b := second.ID
	h.st.UpdateRun(h.ctx, b, map[string]any{"pr_url": "https://github.com/mauza/ai-flow-sandbox/pull/8"})
	for i := 0; i < 6; i++ {
		h.e.Tick(h.ctx)
	}
	if v := h.current(a); v.Node != "soak" {
		t.Fatalf("first run at %s, path %s", v.Node, h.path(a))
	}
	if v := h.current(b); v.Node != "ship" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "Waiting to merge #8: run "+a+"'s release") {
		t.Fatalf("second run should wait: %+v", v)
	}
	if w.merged8 {
		t.Fatal("merged while another release was being verified")
	}
	if err := h.e.Cancel(h.ctx, a); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3 && !w.merged8; i++ {
		h.e.Tick(h.ctx)
	}
	if !w.merged8 {
		t.Fatalf("second run never merged: %s", h.path(b))
	}
}

// A check failing on a few polls inside the sustain window (a rollout's
// replica unavailable for one scrape) is watched, not called degraded.
func TestHealthViolationMustBeSustained(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.9", appStatus: 200,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
	h, id := releaseFlow(t, w, nil, `    ship:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: $fail }
    soak:
      type: action
      action: check_health
      with: { duration: 1h, sustain: 1h }
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`)
	for i := 0; i < 8; i++ {
		h.e.Tick(h.ctx)
	}
	v := h.current(id)
	if v.Node != "soak" || v.Status != store.VisitRunning || !strings.Contains(v.Progress, "watching 5xx rate") {
		t.Fatalf("a short violation must be watched, not degraded: %+v (path %s)", v, h.path(id))
	}
}

// A soak that ends while a check is failing (not yet for the sustain window)
// keeps watching instead of reporting healthy, and passes once it recovers.
func TestSoakEndingMidViolationIsNotHealthy(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.9", appStatus: 200,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
	h, id := releaseFlow(t, w, nil, `    ship:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: $fail }
    soak:
      type: action
      action: check_health
      with: { duration: 1ms, sustain: 1h }
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`)
	for i := 0; i < 8; i++ {
		h.e.Tick(h.ctx)
	}
	if v := h.current(id); v.Node != "soak" || v.Status != store.VisitRunning {
		t.Fatalf("a failing check must not pass the soak: %+v (path %s)", v, h.path(id))
	}
	w.set(func(w *fakeWorld) { w.metric = "0" })
	for i := 0; i < 3; i++ {
		h.e.Tick(h.ctx)
	}
	if r, _ := h.st.GetRun(h.ctx, id); r.Status != store.RunSucceeded {
		t.Fatalf("recovered soak should pass: %s (path %s)", r.Status, h.path(id))
	}
}

// A waiting action whose every poll errors still times out: its deadline
// counts from when it started, not from its first successful poll.
func TestWaitingActionErrorsStillTimeOut(t *testing.T) {
	w := &fakeWorld{down: true}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	if v.Node != "ci" || v.Status != store.VisitRunning || v.Deadline != 0 {
		t.Fatalf("ci should be running without a recorded deadline: %+v", v)
	}
	if err := h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"started_at": store.Now() - 24*time.Hour.Milliseconds()}); err != nil {
		t.Fatal(err)
	}
	h.e.Tick(h.ctx)
	if v, _ := h.st.GetVisit(h.ctx, id, v.Seq); v.Outcome != "timeout" {
		t.Fatalf("ci should time out: %+v (path %s)", v, h.path(id))
	}
}

// A commit pushed after CI passed is not merged on the stale pass.
func TestMergeRequiresCIOnTheCurrentHead(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "oldsha0000000", metric: "0", appStatus: 200, prHead: "pushedlater1",
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	h.e.Tick(h.ctx)
	if w.merges != 0 || !strings.Contains(h.path(id), "ship:conflict") {
		t.Fatalf("merged a head CI never saw: merges=%d path %s", w.merges, h.path(id))
	}
	if v, _ := h.st.Visits(h.ctx, id); !strings.Contains(v[1].Summary, "CI passed on headsha") {
		t.Errorf("summary %q", v[1].Summary)
	}
}

func TestMergeUsesLatestUnfilteredCIResult(t *testing.T) {
	for _, tc := range []struct {
		name, with, conclusion, want string
		noChecks                     bool
	}{
		{name: "named ref resolves to head", with: `ref: topic/ci`, conclusion: "success", want: "merged"},
		{name: "filtered pass omits a failed check", with: `ref: topic/ci, checks: test`, conclusion: "failure", want: "conflict"},
		{name: "no checks supersede earlier pass", with: `ref: topic/ci, settle: 0s`, noChecks: true, want: "conflict"},
		{name: "failure supersedes earlier pass", with: `ref: topic/ci`, conclusion: "failure", want: "conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &fakeWorld{state: "clean", mergeable: true, mainCI: []map[string]any{},
				checks: []map[string]any{{"name": "test", "status": "in_progress"}}}
			h, id := releaseFlow(t, w, nil, `    ship:
      type: gate
      prompt: Run CI again
      outcomes: [retry]
      next: { retry: recheck }
    recheck:
      type: action
      action: wait_for_checks
      with: { `+tc.with+` }
      next: { passed: merge, failed: merge, none: merge, timeout: $fail }
    merge:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: $fail }
    soak:
      type: action
      action: check_health
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`)
			h.e.Tick(h.ctx)
			w.set(func(w *fakeWorld) { w.checks[0]["status"], w.checks[0]["conclusion"] = "completed", "success" })
			// A gate separates the two observations; Tick can advance through
			// several actions in a single call.
			h.e.Tick(h.ctx)
			if got := h.path(id); !strings.HasPrefix(got, "ci:passed") {
				t.Fatalf("baseline CI did not pass: %s", got)
			}
			w.set(func(w *fakeWorld) {
				if tc.noChecks {
					w.checks = nil
				} else {
					w.checks = append(w.checks, map[string]any{"name": "lint", "status": "completed", "conclusion": tc.conclusion})
				}
			})
			must(t, h.e.Decide(h.ctx, id, h.current(id).Seq, "retry", "tester", ""))
			h.e.Tick(h.ctx)
			if got := h.path(id); !strings.Contains(got, "merge:"+tc.want) {
				t.Fatalf("want %s after latest CI result; path %s", tc.want, got)
			}
			w.set(func(w *fakeWorld) {
				if (w.merges == 1) != (tc.want == "merged") {
					t.Errorf("unexpected GitHub merge writes: %d", w.merges)
				}
				for _, ref := range w.checkRefs {
					if ref != "headsha" {
						t.Errorf("checks queried using mutable ref %q", ref)
					}
				}
			})
		})
	}
}

// Deploy settings are pinned when the run starts: loosening a health
// threshold mid-release does not turn a degraded deploy healthy.
func TestDeploySettingsArePinnedPerRun(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.9", appStatus: 200,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
	h, id := releaseHarness(t, w, "1h")
	h.cfg.Projects["sandbox"].Spec.Deploy.Health[0].Max = 100
	for i := 0; i < 8 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	if got := h.path(id); !strings.HasSuffix(got, "soak:degraded") {
		t.Fatalf("the run's own threshold should apply: %s", got)
	}
}

// A failed CI job's failing lines reach the fix step, with how PR CI ran.
func TestCIFailureCarriesTheJobLog(t *testing.T) {
	w := &fakeWorld{checks: []map[string]any{{"id": 77, "name": "web-test", "status": "completed", "conclusion": "failure"}}}
	h, id := releaseHarness(t, w, "1h")
	h.e.Tick(h.ctx)
	v := h.current(id)
	if !strings.Contains(string(v.Outputs), `not ok 285 - Signal Breach`) || !strings.Contains(string(v.Outputs), "lastResult") {
		t.Fatalf("outputs %s", v.Outputs)
	}
	if !strings.Contains(v.Summary, "merge origin/main into the checkout") {
		t.Errorf("summary %q", v.Summary)
	}
}

// A release whose build failed on the merge commit is reported at once, with
// the failure, instead of waiting out the deploy timeout.
func TestFailedReleaseBuildEndsWaitForDeploy(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "oldsha0000000", metric: "0", appStatus: 200,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}},
		mainCI: []map[string]any{{"id": 77, "name": "release", "status": "completed", "conclusion": "failure"}}}
	h, id := releaseHarness(t, w, "1h")
	for i := 0; i < 4 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	if got := h.path(id); !strings.HasSuffix(got, "live:timeout") {
		t.Fatalf("path %s", got)
	}
	var live *store.Visit
	vs, _ := h.st.Visits(h.ctx, id)
	for _, v := range vs {
		if v.Node == "live" {
			live = v
		}
	}
	if !strings.Contains(live.Summary, "deploy pipeline failed (release)") || !strings.Contains(string(live.Outputs), "not ok 285") {
		t.Fatalf("live: %s %s", live.Summary, live.Outputs)
	}
}

const rollbackNodes = `    ship:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: rollback }
    soak:
      type: action
      action: check_health
      with: { duration: 1h }
      next: { healthy: $success, degraded: rollback, timeout: rollback }
    rollback:
      type: action
      action: rollback_deploy
      next: { rolled_back: restored, failed: $fail, timeout: $fail }
    restored:
      type: action
      action: wait_for_deploy
      with: { expect: "${{ run.previous_sha }}" }
      next: { deployed: $fail, timeout: $fail }
`

func TestFastRollbackRestoresThePreviousRelease(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "abcdef0123456", secondVersion: "bbccddeeff", metric: "0.5", appStatus: 200,
		checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
	h, id := releaseFlow(t, w, func(d *config.Deploy) {
		d.Rollback = &config.RollbackSpec{Workflow: "rollback.yml"}
		d.Versions = append(d.Versions, config.VersionProbe{URL: d.Versions[0].URL, Field: "worker"})
		d.ArgoCDApp, d.ArgoCDNamespace = "sandbox-app", "argocd"
	}, strings.Replace(rollbackNodes, "${{ run.previous_sha }}", "previous_release", 1))
	var refreshes []string
	h.e.SetArgoRefresher(func(_ context.Context, ns, app string) error {
		refreshes = append(refreshes, ns+"/"+app)
		return nil
	})

	h.e.Tick(h.ctx) // ci → ship merges → live waits (and asks Argo to refresh)
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Node != "live" || v.Status != store.VisitRunning {
		t.Fatalf("live should wait: %+v (%s)", v, h.path(id))
	}
	if len(refreshes) == 0 || refreshes[0] != "argocd/sandbox-app" {
		t.Fatalf("argo refreshes %v", refreshes)
	}
	vs, _ := h.st.Visits(h.ctx, id)
	if !strings.Contains(string(vs[1].Outputs), `"previous_sha":"oldsha0000000"`) {
		t.Fatalf("merge outputs %s", vs[1].Outputs)
	}

	w.set(func(w *fakeWorld) { w.version, w.secondVersion = "mergedsha0000001", "mergedsha0000001" })
	for i := 0; i < 8 && len(w.dispatches) == 0; i++ {
		h.e.Tick(h.ctx) // deployed → soak degrades → rollback dispatches
	}
	if len(w.dispatches) != 1 {
		t.Fatalf("dispatches %v (%s)", w.dispatches, h.path(id))
	}
	if inputs, _ := w.dispatches[0]["inputs"].(map[string]any); w.dispatches[0]["ref"] != "main" || inputs["sha"] != "mergedsha0000001" {
		t.Errorf("dispatch %v", w.dispatches[0])
	}
	h.e.Tick(h.ctx) // GitHub has not listed the run yet: keep waiting, never re-dispatch
	if v := h.current(id); v.Node != "rollback" || !strings.Contains(v.Progress, "Waiting for GitHub to start") {
		t.Fatalf("%+v", v)
	}
	w.set(func(w *fakeWorld) {
		w.rollbackRun = map[string]any{"id": 42, "status": "in_progress", "html_url": "https://gh/run/42", "created_at": time.Now().UTC().Format(time.RFC3339)}
	})
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Node != "rollback" || !strings.Contains(v.Progress, "in progress") {
		t.Fatalf("%+v", v)
	}
	w.set(func(w *fakeWorld) { w.rollbackRun["status"], w.rollbackRun["conclusion"] = "completed", "success" })
	h.e.Tick(h.ctx) // rolled back → restored waits for the previous commit
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Node != "restored" || !strings.Contains(v.Progress, "abcdef0") {
		t.Fatalf("restored should wait for the previous release: %+v (%s)", v, h.path(id))
	}
	w.set(func(w *fakeWorld) { w.version = "abcdef0123456" })
	h.e.Tick(h.ctx)
	if v := h.current(id); v.Node != "restored" || !strings.Contains(v.Progress, "bbccdde") {
		t.Fatalf("the worker must return to its own baseline: %+v", v)
	}
	w.set(func(w *fakeWorld) { w.secondVersion = "bbccddeeff" })
	h.e.Tick(h.ctx)
	if got := h.path(id); !strings.HasSuffix(got, "soak:degraded rollback:rolled_back restored:deployed") {
		t.Fatalf("path %s", got)
	}
	if out := string(h.current(id).Outputs); !strings.Contains(out, `"restored_baseline":true`) || strings.Contains(out, `"expected_sha"`) {
		t.Fatalf("restoration should record verification, not a single expected artifact: %s", out)
	}
	if len(w.dispatches) != 1 {
		t.Errorf("dispatched %d times", len(w.dispatches))
	}
}

// A rollback workflow can succeed for an externally merged PR or an older run
// that has no pre-merge observation. Route that uncertainty to the report.
func TestRollbackWithoutBaselineRoutesToTimeout(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, merged: true, version: "mergedsha0000001", metric: "0.5", appStatus: 200,
		checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
	h, id := releaseFlow(t, w, func(d *config.Deploy) {
		d.Rollback = &config.RollbackSpec{Workflow: "rollback.yml"}
	}, strings.Replace(rollbackNodes, "${{ run.previous_sha }}", "previous_release", 1))
	for i := 0; i < 12 && len(w.dispatches) == 0; i++ {
		h.e.Tick(h.ctx)
	}
	w.set(func(w *fakeWorld) {
		w.rollbackRun = map[string]any{"id": 42, "status": "completed", "conclusion": "success", "created_at": time.Now().UTC().Format(time.RFC3339)}
	})
	for i := 0; i < 6 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	if v := h.current(id); v.Node != "restored" || v.Outcome != "timeout" || !strings.Contains(v.Summary, "no pre-merge version") {
		t.Fatalf("expected a routed, unconfirmed rollback: %+v (%s)", v, h.path(id))
	}
}

// A rollback dispatch whose reply is lost is not sent a second time: the
// next polls look for the run it started.
func TestLostRollbackReplyIsNotRedispatched(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.5", appStatus: 200, loseReply: true,
		checks: []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}}
	h, id := releaseFlow(t, w, func(d *config.Deploy) { d.Rollback = &config.RollbackSpec{Workflow: "rollback.yml"} }, rollbackNodes)
	for i := 0; i < 10; i++ {
		h.e.Tick(h.ctx)
	}
	if v := h.current(id); v.Node != "rollback" || v.Status != store.VisitRunning {
		t.Fatalf("rollback should be waiting: %+v (%s)", v, h.path(id))
	}
	if len(w.dispatches) != 1 {
		t.Fatalf("dispatched %d times", len(w.dispatches))
	}
	w.set(func(w *fakeWorld) {
		w.rollbackRun = map[string]any{"id": 42, "status": "completed", "conclusion": "success", "html_url": "https://gh/run/42", "created_at": time.Now().UTC().Format(time.RFC3339)}
	})
	h.e.Tick(h.ctx)
	if got := h.path(id); !strings.Contains(got, "rollback:rolled_back") {
		t.Fatalf("path %s", got)
	}
}

func TestFailedRollbackWorkflowIsFailed(t *testing.T) {
	w := &fakeWorld{state: "clean", mergeable: true, version: "mergedsha0000001", metric: "0.5", appStatus: 200,
		checks:      []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
		rollbackRun: map[string]any{"id": 42, "status": "completed", "conclusion": "failure", "html_url": "https://gh/run/42", "created_at": time.Now().UTC().Add(time.Minute).Format(time.RFC3339)}}
	h, id := releaseFlow(t, w, func(d *config.Deploy) { d.Rollback = &config.RollbackSpec{Workflow: "rollback.yml"} }, rollbackNodes)
	for i := 0; i < 10 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	if got := h.path(id); !strings.HasSuffix(got, "rollback:failed") {
		t.Fatalf("path %s", got)
	}
	if !strings.Contains(h.current(id).Summary, "rollback.yml ended failure: https://gh/run/42") {
		t.Errorf("summary %q", h.current(id).Summary)
	}
}
