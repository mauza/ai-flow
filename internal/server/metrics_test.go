package server

import (
	"bufio"
	"fmt"
	"mime"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/app"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

// Names for the run-outcome-metrics scrape contract. The token numerator is
// gross recorded run usage, including failed work; shipped_7d is not retention.
const (
	finishedRuns = "ai_flow_finished_runs_total"
	merged       = "ai_flow_merged_releases_total"
	rolledBack   = "ai_flow_rollbacks_total"
	reverted     = "ai_flow_source_reverts_total"
	shipped      = "ai_flow_shipped_changes_7d"
	limitSkip    = "ai_flow_schedule_limit_skip_seconds"
	runTokens    = "ai_flow_run_tokens_total"
)

type scrapeSample struct {
	labels map[string]string
	value  float64
}

type scrape struct {
	types   map[string]string
	samples map[string][]scrapeSample
}

// Parse the Prometheus text format used by these scalar families, rather than
// relying on label order, whitespace, or substring matches against the body.
var (
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?[ \t]+(\S+)(?:[ \t]+-?[0-9]+)?$`)
	labelField = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*("(?:[^"\\]|\\["\\n])*")\s*(,|$)`)
)

func parseScrape(body string) (*scrape, error) {
	s := &scrape{map[string]string{}, map[string][]scrapeSample{}}
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "# TYPE ") {
			fields := strings.Fields(line)
			if len(fields) != 4 || s.types[fields[2]] != "" || len(s.samples[fields[2]]) != 0 {
				return nil, fmt.Errorf("invalid TYPE line %q", line)
			}
			s.types[fields[2]] = fields[3]
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("invalid sample line %q", line)
		}
		labels := map[string]string{}
		for rest := m[2]; strings.TrimSpace(rest) != ""; {
			field := labelField.FindStringSubmatch(rest)
			if field == nil {
				return nil, fmt.Errorf("invalid labels in %q", line)
			}
			if _, exists := labels[field[1]]; exists {
				return nil, fmt.Errorf("duplicate label %q in %q", field[1], line)
			}
			value, err := strconv.Unquote(field[2])
			if err != nil {
				return nil, err
			}
			labels[field[1]] = value
			rest = rest[len(field[0]):]
		}
		value, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			return nil, fmt.Errorf("invalid sample value in %q: %w", line, err)
		}
		for _, prev := range s.samples[m[1]] {
			if reflect.DeepEqual(prev.labels, labels) {
				return nil, fmt.Errorf("duplicate series in %q", line)
			}
		}
		s.samples[m[1]] = append(s.samples[m[1]], scrapeSample{labels, value})
	}
	return s, scanner.Err()
}

func getScrape(t *testing.T, h http.Handler) *scrape {
	t.Helper()
	r := do(h, "GET", "/metrics", nil)
	media, _, err := mime.ParseMediaType(r.Header().Get("Content-Type"))
	if r.Code != http.StatusOK || err != nil || media != "text/plain" {
		t.Errorf("GET /metrics: want 200 Prometheus text, got %d %q: %.120s", r.Code, r.Header().Get("Content-Type"), r.Body.String())
		return nil
	}
	s, err := parseScrape(r.Body.String())
	if err != nil {
		t.Errorf("GET /metrics: %v", err)
	}
	return s
}

func (s *scrape) want(t *testing.T, name, typ string, want ...scrapeSample) {
	t.Helper()
	if s == nil {
		return // getScrape already reported the HTTP or parse failure.
	}
	if s.types[name] != typ {
		t.Errorf("%s TYPE = %q, want %q", name, s.types[name], typ)
	}
	// Comparing complete label maps checks exact keys and values, including
	// the closed cause set on failed runs.
	got := s.samples[name]
	order := func(v []scrapeSample) {
		sort.Slice(v, func(i, j int) bool { return fmt.Sprint(v[i].labels) < fmt.Sprint(v[j].labels) })
	}
	order(got)
	order(want)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s samples = %+v, want %+v", name, got, want)
	}
}

func projectSample(value float64) scrapeSample {
	return scrapeSample{map[string]string{"project": "sandbox"}, value}
}

func metricOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func metricFlow(t *testing.T, s *Server, name, spec string) string {
	t.Helper()
	model := s.app.Cfg.Current().Catalog.Planner.Model
	spec = strings.ReplaceAll(spec, "TEST_MODEL", model)
	yaml := fmt.Sprintf("apiVersion: ai-flow/v1alpha1\nkind: Flow\nmetadata: {name: %s, project: sandbox}\nspec:\n", name) + spec
	_, err := s.app.Store.SaveFlow(t.Context(), &store.FlowVersion{Name: name, Project: "sandbox", YAML: yaml})
	metricOK(t, err)
	return name
}

// Write the same durable visit fields as an accepted pod/action result, as in
// app's releaseRun fixture. These tests don't need a pod or a real deployment.
func metricVisit(t *testing.T, s *Server, r *store.Run, node, typ, outcome, message, outputs string) *store.Visit {
	t.Helper()
	v, err := s.app.Store.AddVisit(t.Context(), r.ID, node, typ)
	metricOK(t, err)
	status := store.VisitSucceeded
	if message != "" {
		status = store.VisitError
	}
	metricOK(t, s.app.Store.UpdateVisit(t.Context(), r.ID, v.Seq, map[string]any{
		"status": status, "outcome": outcome, "error": message, "outputs": outputs,
		"started_at": v.CreatedAt, "finished_at": store.Now(),
	}))
	return v
}

const (
	releasePR = "https://example.invalid/pull/7"
	revertPR  = "https://example.invalid/pull/8"
)

func metricRun(t *testing.T, s *Server, name, task string) *store.Run {
	t.Helper()
	r, err := s.app.Engine.CreateRun(t.Context(), name, 0, task)
	metricOK(t, err)
	return r
}

func metricRestart(t *testing.T, s *Server) *Server {
	t.Helper()
	// Reconstruct the engine and HTTP server over the same durable state.
	a := &app.App{Cfg: s.app.Cfg, Store: s.app.Store, Hub: s.app.Hub, Quota: s.app.Quota}
	a.Engine = engine.New(a.Cfg, a.Store, nil, a.Hub, nil)
	next, err := New(a, nil, fstest.MapFS{"index.html": {Data: []byte("<html>ui</html>")}})
	metricOK(t, err)
	return next
}

func TestMetricsFinishedRuns(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	ctx := t.Context()
	cases := []struct {
		cause, typ, nodeSpec, outcome, message, outputs string
	}{
		{"limit", "agent", `type: agent, model: TEST_MODEL, prompt: Work, llm: {on_limit: {quota_exhausted: {action: outcome}}}, outcomes: [done], next: {done: $success, limit: $fail}`, "limit", "", `{"limit":"quota_exhausted"}`},
		{"harness", "agent", `type: agent, model: TEST_MODEL, prompt: Work, outcomes: [done], next: {done: $success}`, "", "pi exited without a result: exit status 3", "{}"},
		{"validation", "check", `type: check, run: go test ./..., next: {pass: $success, fail: $fail}`, "fail", "", `{"exit_code":1}`},
		{"ci", "action", `type: action, action: wait_for_checks, next: {passed: $success, failed: $fail, none: $fail, timeout: $fail}`, "failed", "", "{}"},
		{"review", "llm", `uses: preset/code-review, model: TEST_MODEL, next: {approve: $success, changes: $fail}`, "changes", "", "{}"},
		{"deploy", "action", `type: action, action: wait_for_deploy, next: {deployed: $success, timeout: $fail}`, "timeout", "", "{}"},
		{"other", "gate", `type: gate, outcomes: [stop], next: {stop: $fail}`, "stop", "", "{}"},
	}
	want := []scrapeSample{
		{map[string]string{"project": "sandbox", "outcome": "succeeded", "cause": "none"}, 1},
		{map[string]string{"project": "sandbox", "outcome": "canceled", "cause": "none"}, 1},
	}
	for _, tc := range cases {
		name := metricFlow(t, s, "failure-"+tc.cause, "  start: step\n  nodes:\n    step: {"+tc.nodeSpec+"}\n")
		r := metricRun(t, s, name, "")
		metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunRunning, "", store.Now()))
		v := metricVisit(t, s, r, "step", tc.typ, tc.outcome, tc.message, tc.outputs)
		// Free-form data on every failure, including the unknown fallback,
		// must not expand the cause vocabulary or become labels.
		metricOK(t, s.app.Store.UpdateVisit(ctx, r.ID, v.Seq, map[string]any{"summary": "Private title https://example.invalid/pull/567 " + r.Branch}))
		s.app.Engine.Tick(ctx)
		got, err := s.app.Store.GetRun(ctx, r.ID)
		metricOK(t, err)
		if got.Status != store.RunFailed {
			t.Fatalf("%s fixture: got %s, want failed", tc.cause, got.Status)
		}
		count := 1.0
		if tc.cause == "harness" {
			// Unlike replay, an explicit resume starts another attempt.
			_, err := s.app.Engine.Resume(ctx, r.ID, "step", "retry", "test")
			metricOK(t, err)
			retry, err := s.app.Store.LastVisit(ctx, r.ID)
			metricOK(t, err)
			metricOK(t, s.app.Store.UpdateVisit(ctx, r.ID, retry.Seq, map[string]any{
				"status": store.VisitError, "error": tc.message, "finished_at": store.Now(),
			}))
			s.app.Engine.Tick(ctx)
			count++
		}
		want = append(want, scrapeSample{map[string]string{"project": "sandbox", "outcome": "failed", "cause": tc.cause}, count})
	}
	name := metricFlow(t, s, "no-release", `  start: step
  nodes:
    step: {type: gate, outcomes: [ok], next: {ok: $success}}
`)
	done := metricRun(t, s, name, "")
	s.app.Engine.Tick(ctx)
	v, err := s.app.Store.LastVisit(ctx, done.ID)
	metricOK(t, err)
	metricOK(t, s.app.Engine.Decide(ctx, done.ID, v.Seq, "ok", "test", ""))
	s.app.Engine.Tick(ctx)
	cancel := metricRun(t, s, name, "")
	metricOK(t, s.app.Engine.Cancel(ctx, cancel.ID))
	// Leave one run nonterminal to distinguish finished from started runs.
	metricRun(t, s, name, "")
	getScrape(t, s.Handler()).want(t, finishedRuns, "counter", want...)
	s = metricRestart(t, s)
	s.app.Engine.Tick(ctx)
	getScrape(t, s.Handler()).want(t, finishedRuns, "counter", want...)
}

const metricReleaseSpec = `  start: work
  nodes:
    work: {type: agent, model: TEST_MODEL, prompt: Make a change, outcomes: [done, stuck], next: {done: ci, stuck: $fail}}
    ci: {type: action, action: wait_for_checks, next: {passed: ship, failed: $fail, none: $fail, timeout: $fail}}
    ship: {type: action, action: merge_pull_request, next: {merged: live, conflict: $fail, blocked: $fail, timeout: $fail}}
    live: {type: action, action: wait_for_deploy, next: {deployed: soak, timeout: back}}
    soak: {type: action, action: check_health, next: {healthy: $success, degraded: back, timeout: $fail}}
    back: {type: action, action: rollback_deploy, next: {rolled_back: restored, failed: $fail, timeout: $fail}}
    restored: {type: action, action: wait_for_deploy, with: {expect: '${{ run.previous_sha }}'}, next: {deployed: revert, timeout: $fail}}
    revert: {uses: preset/revert-deploy, grants: ['repo/ai-flow-sandbox:write'], next: {pass: revert_pr, fail: $fail}}
    revert_pr: {type: action, action: open_pull_request, with: {title: 'Revert: change'}, next: {done: revert_ci}}
    revert_ci: {type: action, action: wait_for_checks, next: {passed: revert_merge, failed: $fail, none: $fail, timeout: $fail}}
    revert_merge: {type: action, action: merge_pull_request, next: {merged: $fail, conflict: $fail, blocked: $fail, timeout: $fail}}
`

func metricRelease(t *testing.T) (*Server, string) {
	t.Helper()
	s := testServer(t, "")
	s.app.Cfg.Current().Projects["sandbox"].Spec.Deploy = &config.Deploy{
		Branch: "main", URL: "http://example.invalid", Versions: []config.VersionProbe{{URL: "http://example.invalid/version"}},
		Rollback: &config.RollbackSpec{Workflow: "rollback.yml"},
	}
	s = metricRestart(t, s)
	return s, metricFlow(t, s, "release", metricReleaseSpec)
}

func metricCard(t *testing.T, s *Server) string {
	t.Helper()
	task := &store.Task{ID: "card-task-id", Source: app.SourceStoryMap, Project: "sandbox", Title: "Private card title"}
	metricOK(t, s.app.Store.CreateTask(t.Context(), task))
	metricOK(t, s.app.Store.SetKV(t.Context(), "storymap/scope/sandbox/example/"+task.ID,
		`{"map":"example","kind":"task","id":"ship-card","tasks":["ship-card"]}`))
	return task.ID
}

func TestMetricsReleaseWindowAndTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, name := metricRelease(t)
		ctx := t.Context()
		visit := func(r *store.Run, node, typ, outcome, out string) *store.Visit {
			return metricVisit(t, s, r, node, typ, outcome, "", out)
		}
		failed := metricRun(t, s, name, "")
		metricOK(t, s.app.Store.SetRunState(ctx, failed, store.RunRunning, "", store.Now()))
		f := visit(failed, "work", "agent", "stuck", "{}")
		metricOK(t, s.app.Store.AddUsage(ctx, failed.ID, f.Seq, "test-model", 50, 10, 25, 0))
		s.app.Engine.Tick(ctx) // consume the failed result
		got, err := s.app.Store.GetRun(ctx, failed.ID)
		metricOK(t, err)
		if got.Status != store.RunFailed {
			t.Fatalf("failed work fixture: %s", got.Status)
		}
		_, err = s.app.Engine.Resume(ctx, failed.ID, "work", "try again", "test")
		metricOK(t, err)
		retry, err := s.app.Store.LastVisit(ctx, failed.ID)
		metricOK(t, err)
		metricOK(t, s.app.Store.AddUsage(ctx, failed.ID, retry.Seq, "test-model", 12, 5, 0, 0))
		metricOK(t, s.app.Store.UpdateVisit(ctx, failed.ID, retry.Seq, map[string]any{
			"status": store.VisitSucceeded, "outcome": "stuck", "finished_at": store.Now(),
		}))
		s.app.Engine.Tick(ctx)
		r := metricRun(t, s, name, metricCard(t, s))
		metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunRunning, "", store.Now()))
		metricOK(t, s.app.Store.UpdateRun(ctx, r.ID, map[string]any{"pr_url": releasePR}))
		v := visit(r, "work", "agent", "done", "{}")
		metricOK(t, s.app.Store.AddUsage(ctx, r.ID, v.Seq, "test-model", 100, 20, 60, 0))
		metricOK(t, s.app.Store.AddUsage(ctx, r.ID, v.Seq, "test-model", 30, 10, 5, 0))
		visit(r, "ci", "action", "passed", "{}")
		visit(r, "ship", "action", "merged", `{"number":7,"url":"https://example.invalid/pull/7","sha":"aaa1111","previous_sha":"old1111"}`)
		assertRelease := func(wantLive float64) {
			m := getScrape(t, s.Handler())
			m.want(t, merged, "counter", projectSample(1))
			m.want(t, shipped, "gauge", projectSample(wantLive))
			// Gross input + output: 160 for the shipment and 60 + 17 for
			// failed work. A resume must neither reset nor recharge earlier usage.
			m.want(t, runTokens, "counter", projectSample(237))
		}
		assertRelease(0) // a merge by itself is not a verified shipment
		time.Sleep(time.Hour)
		visit(r, "live", "action", "deployed", `{"version":"aaa1111"}`)
		assertRelease(0) // rollout confirmed, but health has not passed
		visit(r, "soak", "action", "healthy", `{"polls":3}`)
		s.app.Engine.Tick(ctx)
		got, err = s.app.Store.GetRun(ctx, r.ID)
		metricOK(t, err)
		if got.Status != store.RunSucceeded {
			t.Fatalf("healthy release fixture: %s", got.Status)
		}
		assertRelease(1)
		s = metricRestart(t, s)
		s.app.Engine.Tick(ctx)
		assertRelease(1)
		time.Sleep(7*24*time.Hour - time.Hour - time.Second)
		assertRelease(1)
		time.Sleep(2 * time.Second)
		assertRelease(0) // expire by merge time, not soak/finish time
	})
}

func TestMetricsRollbackAndSourceRevert(t *testing.T) {
	s, name := metricRelease(t)
	ctx := t.Context()
	r := metricRun(t, s, name, metricCard(t, s))
	metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunRunning, "", store.Now()))
	metricOK(t, s.app.Store.UpdateRun(ctx, r.ID, map[string]any{"pr_url": releasePR}))
	visit := func(node, typ, outcome, out string) *store.Visit {
		return metricVisit(t, s, r, node, typ, outcome, "", out)
	}
	visit("ci", "action", "passed", "{}")
	visit("ship", "action", "merged", `{"number":7,"url":"https://example.invalid/pull/7","sha":"aaa1111","previous_sha":"old1111"}`)
	visit("live", "action", "deployed", `{"version":"aaa1111"}`)
	visit("soak", "action", "degraded", `{"violations":["5xx rate"],"polls":3}`)
	assertUndo := func(merges, rollbacks, reverts float64) {
		m := getScrape(t, s.Handler())
		m.want(t, merged, "counter", projectSample(merges))
		m.want(t, shipped, "gauge", projectSample(0))
		m.want(t, rolledBack, "counter", projectSample(rollbacks))
		m.want(t, reverted, "counter", projectSample(reverts))
	}
	assertUndo(1, 0, 0)
	v := visit("back", "action", "rolled_back", `{"previous":"old1111","url":"https://example.invalid/actions/runs/42"}`)
	metricOK(t, s.app.Store.SetKV(ctx, fmt.Sprintf("dispatch/%s/%d", r.ID, v.Seq), fmt.Sprintf("%d:42", v.CreatedAt)))
	getScrape(t, s.Handler()).want(t, "ai_flow_verified_restorations_total", "counter", projectSample(0))
	visit("restored", "action", "deployed", `{"version":"old2222","restored_baseline":true}`)
	getScrape(t, s.Handler()).want(t, "ai_flow_verified_restorations_total", "counter", projectSample(1))
	v = visit("revert", "check", "pass", `{"exit_code":0}`)
	metricOK(t, s.app.Store.UpdateVisit(ctx, r.ID, v.Seq, map[string]any{"commit_sha": "bbb2222"}))
	visit("revert_pr", "action", "done", `{"number":8,"url":"https://example.invalid/pull/8"}`)
	metricOK(t, s.app.Store.UpdateRun(ctx, r.ID, map[string]any{"pr_url": revertPR}))
	assertUndo(1, 1, 0) // restoring an artifact or preparing a revert is not a source revert
	visit("revert_ci", "action", "passed", "{}")
	visit("revert_merge", "action", "merged", `{"number":8,"url":"https://example.invalid/pull/8","sha":"ccc3333","previous_sha":"aaa1111"}`)
	s.app.Engine.Tick(ctx)
	got, err := s.app.Store.GetRun(ctx, r.ID)
	metricOK(t, err)
	if got.Status != store.RunFailed {
		t.Fatalf("reverting flow should end failed: %+v", got)
	}
	assertUndo(2, 1, 1)
	s = metricRestart(t, s)
	s.app.Engine.Tick(ctx)
	assertUndo(2, 1, 1)
}

func TestMetricsScheduleLimitSkip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := metricRestart(t, testServer(t, ""))
		cfg := s.app.Cfg.Current()
		upstream := cfg.Catalog.Models[cfg.Catalog.Planner.Model].Upstream
		up := cfg.Env.LLM.Upstreams[upstream]
		up.Quota = &config.UpstreamQuota{TokensWeekly: 100_000}
		cfg.Env.LLM.Upstreams[upstream] = up
		cfg.Env.LLM.Pacing = config.Pacing{}
		name := metricFlow(t, s, "sweep", `  start: decide
  nodes:
    decide: {type: gate, outcomes: [ok], next: {ok: $success}}
`)
		cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
			Name: "periodic", Every: flow.Duration{Duration: time.Hour}, Flow: name,
		}}
		s.app.Quota = quota.New(s.app.Cfg, s.app.Store)
		s.app.Quota.RecordLimitHit(upstream, time.Minute)
		trigger := func(want string) {
			t.Helper()
			st, err := s.app.TriggerSchedule(t.Context(), "sandbox", "periodic", false)
			metricOK(t, err)
			if st.LastStatus != want || (want == "skipped" && !strings.HasPrefix(st.LastReason, "quota hold:")) {
				t.Fatalf("schedule: got %+v, want %s", st, want)
			}
		}
		assertAge := func(seconds float64) {
			getScrape(t, s.Handler()).want(t, limitSkip, "gauge", scrapeSample{map[string]string{"project": "sandbox", "schedule": "periodic"}, seconds})
		}
		trigger("skipped")
		assertAge(0)
		time.Sleep(12 * time.Second)
		trigger("skipped") // retries do not reset the start of the same hold
		assertAge(12)
		s = metricRestart(t, s)
		time.Sleep(8 * time.Second)
		assertAge(20)
		time.Sleep(41 * time.Second)
		trigger("started")
		assertAge(0)
	})
}
