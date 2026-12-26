package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

type auditCallCase struct {
	name           string
	work, upstream int
}

func TestSelfHoningAuditCallBoundFixture(t *testing.T) {
	const shippedCap = 16
	testContinuousAuditCallBound(t, shippedCap, false, []auditCallCase{
		{"exhausted", 17, 16},
		{"completed", 3, 3},
	})
}

func TestContinuousAuditConfiguredCallLimit(t *testing.T) {
	testContinuousAuditCallBound(t, 2, true, []auditCallCase{
		{"over_limit", 3, 2},
		{"below_limit", 1, 1},
	})
}

func testContinuousAuditCallBound(t *testing.T, wantCap int, overrideCap bool, cases []auditCallCase) {
	t.Helper()
	const (
		audit      = "sweep_audit"
		projectMap = "SQLite takes an exclusive lock before enabling WAL."
		mapCommit  = "abc1234"
	)
	type candidate struct {
		Key   string `json:"key"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	proposals := []candidate{
		{"disk-pressure", "Report disk pressure", "Race compilation ran out of space without a storage warning; inspect storage.go and verify with go test -run TestDiskWarning."},
		{"quota-reset", "Report quota reset", "The harness reported a 40-minute reset but the display showed zero; inspect quota.go and verify with go test -run TestResetTime."},
		{"stale-summary", "Refresh stale summary", "A report kept the old status after reconciliation; inspect summary.go and verify with go test -run TestRefreshStatus."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if overrideCap {
				h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.ModelCalls = new(wantCap)
			}
			// No real telemetry, checkout, model provider, or task creation.
			h.cfg.Env.Metrics.URL = ""
			h.cfg.Projects["sandbox"].Spec.Repo = ""
			var children []engine.ChildTask
			h.e.SetTaskCreator(func(_ context.Context, c engine.ChildTask) (string, bool, error) {
				children = append(children, c)
				return c.Key, true, nil
			})
			pm, err := json.Marshal(engine.ProjectMap{Markdown: projectMap, Commit: mapCommit, Node: "earlier_audit"})
			must(t, err)
			must(t, h.st.SetKV(h.ctx, "knowledge/sandbox/map", string(pm)))
			brief := "Use template/continuous-audit.\n\n## Fleet evidence (7d)\n" + proposals[0].Body + "\n" + proposals[1].Body
			must(t, h.st.CreateTask(h.ctx, &store.Task{
				ID: "t-audit", Source: "manual", Title: "Audit fleet failures", Body: brief, Project: "sandbox",
			}))
			_, err = h.st.SaveFlow(h.ctx, &store.FlowVersion{Name: "f", Project: "sandbox", TaskID: "t-audit", YAML: header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`})
			must(t, err)
			r, err := h.e.CreateRun(h.ctx, "f", 0, "")
			must(t, err)
			for range 3 {
				h.e.Tick(h.ctx)
			}
			v, err := h.st.LastVisit(h.ctx, r.ID)
			must(t, err)
			if v == nil || v.Node != audit || v.LaunchState != "launched" {
				t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(r.ID))
			}
			res, err := h.e.Resolved(h.ctx, h.run(r.ID))
			must(t, err)
			limits := res.Nodes[audit].LLM.Limits
			if limits == nil || limits.ModelCalls == nil {
				t.Fatalf("resolved %s model-call cap is unset; want %d", audit, wantCap)
			}
			cap := *limits.ModelCalls
			if cap != wantCap {
				t.Errorf("resolved %s model-call cap = %d; want %d", audit, cap, wantCap)
			}

			// The configured-cap cases have no proposals; the shipped-cap cases
			// reserve the final candidate for the last scripted request.
			replies := make([]*candidate, tc.work)
			if !overrideCap {
				for i := range proposals[:len(proposals)-1] {
					replies[i] = &proposals[i]
				}
				replies[tc.work-1] = &proposals[len(proposals)-1]
			}
			contents := make([][]byte, len(replies))
			for i, reply := range replies {
				b, err := json.Marshal(reply)
				must(t, err)
				contents[i], err = json.Marshal(string(b))
				must(t, err)
			}

			signer := grant.New([]byte("test-signing-key"))
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
			must(t, err)
			mux := http.NewServeMux()
			var calls atomic.Int32
			mux.HandleFunc("POST /llm/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				call := int(calls.Add(1))
				if call > len(contents) {
					http.Error(w, "fixture script exhausted", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%s}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, contents[call-1])
			})
			mux.Handle("/", broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
			srv := httptest.NewServer(mux)
			defer srv.Close()
			h.cfg.Env.Server.PodURL = srv.URL

			// Fake pi drives the real shim with a fixed request count, ignoring
			// prompt guidance and building the result only after all replies arrive.
			outcome := "proposed"
			outputs := map[string]any{"project_map": projectMap, "map_commit": mapCommit}
			if overrideCap {
				outcome, outputs = "clean", map[string]any{}
			}
			result, err := json.Marshal(map[string]any{
				"outcome": outcome, "summary": "Audit fixture completed", "outputs": outputs,
			})
			must(t, err)
			work := t.TempDir()
			pi := filepath.Join(work, "fake-pi")
			must(t, os.WriteFile(pi, []byte(fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(result + '.invocations', 'a+') as f:
    retry = f.tell() != 0
    f.write('invoked\n')
if retry:
    raise SystemExit('unexpected retry')
with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
    url = json.load(f)['providers']['ai-flow']['baseUrl']
request = urllib.request.Request(url + '/chat/completions',
    data=b'{"messages":[{"role":"user","content":"continue the audit"}]}',
    headers={'Content-Type': 'application/json'})
proposals = []
for i in range(1, %d + 1):
    with open(result + '.attempts', 'a') as f:
        f.write(str(i) + '\n')
    with urllib.request.urlopen(request, timeout=2) as response:
        proposal = json.loads(json.load(response)['choices'][0]['message']['content'])
    if proposal is not None:
        proposals.append(proposal)
completed = json.loads(%q)
if proposals:
    completed['outputs']['proposals'] = proposals
with open(result, 'w') as f:
    json.dump(completed, f)
`, tc.work, string(result))), 0o700))
			t.Setenv("AI_FLOW_PI", pi)
			t.Setenv(runner.EnvPodURL, srv.URL)
			t.Setenv(runner.EnvLaunchToken, token)
			t.Setenv(runner.EnvWorkDir, work)
			ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
			defer cancel()
			must(t, runner.Main(ctx))
			for range 3 {
				h.e.Tick(h.ctx)
			}

			read := func(path string) string {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(work, "flow", path))
				must(t, err)
				return string(b)
			}
			attempts := strings.Count(read("result.json.attempts"), "\n")
			if attempts != tc.work {
				t.Errorf("fake pi attempted %d requests; want %d", attempts, tc.work)
			}
			if got := strings.Count(read("result.json.invocations"), "\n"); got != 1 || len(h.l.launched) != 1 {
				t.Errorf("audit retried: harness invocations = %d, job launches = %d; want one each", got, len(h.l.launched))
			}
			dispatched := int(calls.Load())
			if dispatched != tc.upstream || dispatched > cap {
				t.Errorf("audit dispatched %d fake model calls; want %d and at most %d", dispatched, tc.upstream, cap)
			}
			v, err = h.st.GetVisit(h.ctx, r.ID, v.Seq)
			must(t, err)
			r = h.run(r.ID)
			stop := r.TerminalCause
			if r.Status == store.RunSucceeded {
				stop = "completed"
			}
			t.Logf("attempted=%d fake_model_calls=%d configured_cap=%d stop=%q visit_error=%q", attempts, dispatched, cap, stop, v.Error)
			if tc.work > wantCap {
				wantErr := fmt.Sprintf("budget_exceeded: model-call limit %d reached", wantCap)
				if v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr {
					t.Errorf("want exhaustion without a successful audit outcome: status=%s outcome=%q error=%q", v.Status, v.Outcome, v.Error)
				}
				var out map[string]any
				must(t, json.Unmarshal(v.Outputs, &out))
				if out["limit"] != flow.LimitBudgetExceeded || out["step_id"] != audit || out["model_call_limit"] != float64(wantCap) {
					t.Errorf("want typed exhaustion details, got %s", v.Outputs)
				}
				for _, key := range []string{"proposals", "project_map", "map_commit"} {
					if _, ok := out[key]; ok {
						t.Errorf("exhausted audit published %s: %s", key, v.Outputs)
					}
				}
				if saved := h.e.ProjectMap(h.ctx, "sandbox"); saved == nil || saved.Node != "earlier_audit" || saved.RunID != "" || saved.Markdown != projectMap || saved.Commit != mapCommit {
					t.Errorf("exhausted audit changed the project map: %+v", saved)
				}
				if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || len(children) != 0 {
					t.Errorf("want terminal budget failure without follow-up work: status=%s cause=%q spawned=%d", r.Status, r.TerminalCause, len(children))
				}
				return
			}

			if r.Status != store.RunSucceeded || v.Status != store.VisitSucceeded || v.Outcome != outcome {
				t.Fatalf("under-cap audit did not complete: run=%s visit=%s outcome=%q error=%q (path: %s)", r.Status, v.Status, v.Outcome, v.Error, h.path(r.ID))
			}
			if overrideCap {
				return
			}
			system := read("system.md")
			for _, evidence := range []string{"## Project map", projectMap, "git diff --stat " + mapCommit + "..HEAD", "## Fleet evidence (7d)", proposals[0].Body, proposals[1].Body} {
				if !strings.Contains(system, evidence) {
					t.Errorf("audit context missing %q", evidence)
				}
			}
			var out struct {
				Proposals []candidate `json:"proposals"`
			}
			must(t, json.Unmarshal(v.Outputs, &out))
			if !reflect.DeepEqual(out.Proposals, proposals) {
				t.Errorf("audit proposal evidence changed: got %+v, want %+v", out.Proposals, proposals)
			}
			if saved := h.e.ProjectMap(h.ctx, "sandbox"); saved == nil || saved.Markdown != projectMap || saved.Commit != mapCommit || saved.RunID != r.ID {
				t.Errorf("completed audit did not preserve map evidence: %+v", saved)
			}
			// The catalog can return three proposals, but dispatches only two.
			if len(children) != 2 {
				t.Fatalf("spawned %d follow-up tasks; want unchanged limit of 2", len(children))
			}
			for i, child := range children {
				if want := proposals[i]; child.Key != want.Key || child.Title != want.Title || child.Body != want.Body {
					t.Errorf("follow-up %d lost candidate evidence: %+v", i, child)
				}
			}
		})
	}
}

func TestContinuousAuditDispatchLimitOptIn(t *testing.T) {
	cfg, err := config.Load("../../deploy/config")
	must(t, err)

	for _, tc := range []struct {
		name, uses, node string
		next             string
		want             *int
	}{
		{"template", "template/continuous-audit", "sweep_audit", "created: $success, clean: $success", new(400_000)},
		{"preset_only", "preset/codebase-audit", "sweep", "proposed: $success, clean: $success", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(header + `  start: sweep
  nodes:
    sweep:
      uses: ` + tc.uses + `
      model: ` + testModel + `
      next: { ` + tc.next + ` }
`))
			must(t, err)
			n := resolve.Resolve(f, cfg).Nodes[tc.node]
			if n == nil {
				t.Fatalf("missing resolved node %s", tc.node)
			}
			var got *int
			if n.LLM.Limits != nil {
				got = n.LLM.Limits.InputTokens
			}
			if tc.want == nil {
				if got != nil {
					t.Errorf("%s has input-token cap %d; want uncapped", tc.node, *got)
				}
			} else if got == nil {
				t.Errorf("%s has no input-token cap; want %d", tc.node, *tc.want)
			} else if *got != *tc.want {
				t.Errorf("%s has input-token cap %d; want %d", tc.node, *got, *tc.want)
			}
		})
	}
}

func TestAuditInvestigationDispatchLimit(t *testing.T) {
	const (
		audit          = "sweep_audit"
		ceiling        = 100
		attemptsWanted = 3
	)
	for _, tc := range []struct {
		name                  string
		limit                 *int
		total, wantDispatches int
	}{
		{"exact", new(ceiling), ceiling, 2},
		{"overshoot", new(ceiling), ceiling + 25, 2},
		{"uncapped", nil, ceiling + 25, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.Env.Metrics.URL = ""
			h.cfg.Projects["sandbox"].Spec.Repo = ""
			// Override the shipped ceiling to exercise the dispatch boundary and opt-out.
			h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.InputTokens = tc.limit
			var spawned int
			h.e.SetTaskCreator(func(_ context.Context, c engine.ChildTask) (string, bool, error) {
				spawned++
				return c.Key, true, nil
			})
			must(t, h.st.CreateTask(h.ctx, &store.Task{
				ID: "t-audit", Source: "manual", Title: "Audit fleet failures", Project: "sandbox",
			}))
			_, err := h.st.SaveFlow(h.ctx, &store.FlowVersion{Name: "f", Project: "sandbox", TaskID: "t-audit", YAML: header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`})
			must(t, err)
			r, err := h.e.CreateRun(h.ctx, "f", 0, "")
			must(t, err)
			for range 3 {
				h.e.Tick(h.ctx)
			}
			v, err := h.st.LastVisit(h.ctx, r.ID)
			must(t, err)
			if v == nil || v.Node != audit || v.LaunchState != "launched" {
				t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(r.ID))
			}
			res, err := h.e.Resolved(h.ctx, h.run(r.ID))
			must(t, err)
			l := res.Nodes[audit].LLM.Limits
			if l == nil || !reflect.DeepEqual(l.InputTokens, tc.limit) || l.ModelCalls == nil || *l.ModelCalls < attemptsWanted {
				t.Fatalf("expected fixture input ceiling and a model-call cap allowing all attempts; got %+v", l)
			}

			signer := grant.New([]byte("test-signing-key"))
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
			must(t, err)
			mux := http.NewServeMux()
			var calls atomic.Int32
			mux.HandleFunc("POST /llm/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				// The second successful response reaches or overshoots the ceiling.
				prompt := 1
				switch calls.Add(1) {
				case 1:
					prompt = 40
				case 2:
					prompt = tc.total - 40
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":150,"prompt_tokens_details":{"cached_tokens":%d}}}`, prompt, prompt)
			})
			mux.Handle("/", broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
			srv := httptest.NewServer(mux)
			defer srv.Close()
			h.cfg.Env.Server.PodURL = srv.URL

			work := t.TempDir()
			pi := filepath.Join(work, "fake-pi")
			must(t, os.WriteFile(pi, []byte(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(result + '.attempts', 'x') as attempts:
    with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
        url = json.load(f)['providers']['ai-flow']['baseUrl']
    request = urllib.request.Request(url + '/chat/completions',
        data=b'{"messages":[{"role":"user","content":"continue the audit"}]}',
        headers={'Content-Type': 'application/json'})
    used = 0
    for _ in range(3):
        attempts.write(str(used) + '\n')
        attempts.flush()
        with urllib.request.urlopen(request, timeout=2) as response:
            used += json.load(response)['usage']['prompt_tokens']
with open(result, 'w') as f:
    json.dump({'outcome': 'proposed', 'summary': 'Audit completed', 'outputs': {'proposals': [
        {'key': 'disk-pressure', 'title': 'Report disk pressure', 'body': 'Report storage warnings before race compilation runs out of space.'}
    ]}}, f)
`), 0o700))
			t.Setenv("AI_FLOW_PI", pi)
			t.Setenv(runner.EnvPodURL, srv.URL)
			t.Setenv(runner.EnvLaunchToken, token)
			t.Setenv(runner.EnvWorkDir, work)
			ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
			defer cancel()
			must(t, runner.Main(ctx))
			for range 3 {
				h.e.Tick(h.ctx)
			}

			attempts, err := os.ReadFile(filepath.Join(work, "flow", "result.json.attempts"))
			must(t, err)
			if string(attempts) != fmt.Sprintf("0\n40\n%d\n", tc.total) {
				t.Fatalf("expected attempts at cumulative prompt usage 0, 40, and %d; got %q", tc.total, attempts)
			}
			r = h.run(r.ID)
			t.Logf("attempted=3 dispatched=%d status=%s terminal_cause=%q spawned=%d", calls.Load(), r.Status, r.TerminalCause, spawned)
			if got := int(calls.Load()); got != tc.wantDispatches {
				t.Fatalf("fake provider received %d requests; want %d", got, tc.wantDispatches)
			}
			v, err = h.st.GetVisit(h.ctx, r.ID, v.Seq)
			must(t, err)
			if tc.limit == nil {
				if r.Status != store.RunSucceeded || v.Status != store.VisitSucceeded || v.Outcome != "proposed" || spawned != 1 {
					t.Errorf("uncapped audit did not complete: status=%s visit=%s outcome=%q error=%q spawned=%d", r.Status, v.Status, v.Outcome, v.Error, spawned)
				}
				return
			}
			if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || spawned != 0 || len(h.l.launched) != 1 {
				t.Errorf("want terminal budget failure without retries or follow-up work: status=%s cause=%q launches=%d spawned=%d", r.Status, r.TerminalCause, len(h.l.launched), spawned)
			}
			wantErr := fmt.Sprintf("budget_exceeded: input-token limit %d reached", ceiling)
			if v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr {
				t.Errorf("want deterministic exhaustion: status=%s outcome=%q error=%q", v.Status, v.Outcome, v.Error)
			}
			var out map[string]any
			must(t, json.Unmarshal(v.Outputs, &out))
			want := map[string]any{"limit": flow.LimitBudgetExceeded, "step_id": audit, "input_token_limit": float64(ceiling)}
			if !reflect.DeepEqual(out, want) {
				t.Errorf("want typed exhaustion details %v, got %s", want, v.Outputs)
			}
		})
	}
}

func TestAuditInputTokenBudgetAdmission(t *testing.T) {
	const (
		audit    = "sweep_audit"
		firstIn  = 40
		secondIn = 7
		// Compact, non-streaming JSON as sent by the shim, including the model.
		wire     = `{"messages":[{"content":"continue the audit","role":"user"}],"model":"` + testModel + `","stream":false}`
		estimate = (len(wire) + 3) / 4
	)
	// The fit case must fit both at admission and after recording the reply.
	// Keep its remainder exactly equal to the estimate to test the boundary.
	if secondIn > estimate {
		t.Fatalf("invalid fit fixture: second reply reports %d input tokens, exceeding the %d-token remainder", secondIn, estimate)
	}
	for _, tc := range []struct {
		name      string
		remaining int
		wantCalls int64
	}{
		{"exceeds_remainder", estimate - 1, 1},
		{"fits_remainder", estimate, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Using the first request's smaller estimate instead of observed
			// usage would admit the second request in both cases.
			ceiling := firstIn + tc.remaining
			h := newHarness(t)
			h.cfg.Env.Metrics.URL = ""
			h.cfg.Projects["sandbox"].Spec.Repo = ""
			h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.InputTokens = new(ceiling)

			// Both scripted replies succeed, so a stray dispatch cannot be
			// mistaken for a budget stop caused by a provider error.
			var calls atomic.Int64
			mux := http.NewServeMux()
			mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				in := secondIn
				if calls.Add(1) == 1 {
					in = firstIn
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, in)
			})
			provider := httptest.NewServer(mux)
			defer provider.Close()
			for name := range h.cfg.Env.LLM.Upstreams {
				h.cfg.Env.LLM.Upstreams[name] = config.Upstream{BaseURL: provider.URL}
			}
			signer := grant.New([]byte("test-signing-key"))
			srv := httptest.NewServer(broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
			defer srv.Close()
			h.cfg.Env.Server.PodURL = srv.URL

			id := h.flow(header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`)
			h.ticks(2)
			v, err := h.st.LastVisit(h.ctx, id)
			must(t, err)
			if v == nil || v.Node != audit || v.LaunchState != "launched" {
				t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(id))
			}
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: id, Seq: v.Seq}, time.Minute)
			must(t, err)

			work := t.TempDir()
			pi := filepath.Join(work, "fake-pi")
			must(t, os.WriteFile(pi, []byte(fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
    url = json.load(f)['providers']['ai-flow']['baseUrl']
request = urllib.request.Request(url + '/chat/completions', data=b%q,
    headers={'Content-Type': 'application/json'})
with open(result + '.attempts', 'x') as attempts:
    used = 0
    for _ in range(2):
        attempts.write(str(used) + '\n')
        attempts.flush()
        with urllib.request.urlopen(request, timeout=2) as response:
            used += json.load(response)['usage']['prompt_tokens']
with open(result, 'w') as f:
    json.dump({'outcome': 'clean', 'summary': 'Audit completed', 'outputs': {}}, f)
`, wire)), 0o700))
			t.Setenv("AI_FLOW_PI", pi)
			t.Setenv(runner.EnvPodURL, srv.URL)
			t.Setenv(runner.EnvLaunchToken, token)
			t.Setenv(runner.EnvWorkDir, work)
			ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
			defer cancel()
			must(t, runner.Main(ctx))
			h.ticks(3)

			attempts, err := os.ReadFile(filepath.Join(work, "flow", "result.json.attempts"))
			must(t, err)
			if want := fmt.Sprintf("0\n%d\n", firstIn); string(attempts) != want {
				t.Fatalf("audit attempts by observed input: got %q, want %q", attempts, want)
			}
			r := h.run(id)
			v, err = h.st.GetVisit(h.ctx, id, v.Seq)
			must(t, err)
			t.Logf("ceiling=%d observed_before_second=%d remaining=%d estimate=%d dispatched=%d recorded_input=%d run=%s cause=%q", ceiling, firstIn, tc.remaining, estimate, calls.Load(), v.TokensIn, r.Status, r.TerminalCause)
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("provider received %d dispatches; want %d", got, tc.wantCalls)
			}
			wantIn := firstIn + (tc.wantCalls-1)*secondIn
			if v.TokensIn != wantIn || v.LLMCalls != tc.wantCalls {
				t.Errorf("visit recorded %d input tokens across %d calls; want %d across %d", v.TokensIn, v.LLMCalls, wantIn, tc.wantCalls)
			}
			if tc.wantCalls == 2 {
				if v.TokensIn > int64(ceiling) {
					t.Errorf("within-remainder audit recorded %d input tokens above ceiling %d", v.TokensIn, ceiling)
				}
				if r.Status != store.RunSucceeded || v.Status != store.VisitSucceeded || v.Outcome != "clean" {
					t.Errorf("within-remainder audit did not complete: run=%s visit=%s outcome=%q error=%q", r.Status, v.Status, v.Outcome, v.Error)
				}
				return
			}
			wantErr := fmt.Sprintf("budget_exceeded: request exceeds remaining input-token budget (limit %d)", ceiling)
			if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr {
				t.Errorf("want terminal input-budget stop: run=%s cause=%q visit=%s outcome=%q error=%q", r.Status, r.TerminalCause, v.Status, v.Outcome, v.Error)
			}
			var out map[string]any
			must(t, json.Unmarshal(v.Outputs, &out))
			want := map[string]any{"limit": flow.LimitBudgetExceeded, "step_id": audit, "input_token_limit": float64(ceiling)}
			if !reflect.DeepEqual(out, want) {
				t.Errorf("want typed input-budget details %v, got %s", want, v.Outputs)
			}
		})
	}
}

func TestScheduledContinuousAuditInputLimit(t *testing.T) {
	const childEnv = "AI_FLOW_SCHEDULED_AUDIT_FIXTURE_CHILD"
	if os.Getenv(childEnv) != "1" {
		// A context inside the fixture cannot interrupt store setup or server
		// cleanup. Bound the whole test in a child, with time to print Go's
		// timeout stack trace before the parent kills it as a backstop.
		bin, err := os.Executable()
		must(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "-test.run=^TestScheduledContinuousAuditInputLimit$", "-test.timeout=15s", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("scheduled audit fixture timed out: %v\n%s", ctx.Err(), out)
		}
		if err != nil {
			t.Fatalf("scheduled audit fixture failed: %v\n%s", err, out)
		}
		t.Logf("scheduled audit fixture output:\n%s", out)
		return
	}

	const (
		audit   = "sweep_audit"
		ceiling = 512
	)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := newHarness(t)
	h.ctx = ctx
	h.cfg.Env.Metrics.URL = ""
	h.cfg.Projects["sandbox"].Spec.Repo = ""
	h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.InputTokens = new(ceiling)

	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		in := 1
		if calls.Add(1) == 1 {
			in = 256
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, in)
	})
	provider := httptest.NewServer(mux)
	defer provider.Close()
	for name := range h.cfg.Env.LLM.Upstreams {
		h.cfg.Env.LLM.Upstreams[name] = config.Upstream{BaseURL: provider.URL}
	}
	signer := grant.New([]byte("test-signing-key"))
	srv := httptest.NewServer(broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
	defer srv.Close()
	h.cfg.Env.Server.PodURL = srv.URL

	// Seed the scheduler's task and the planner's saved template invocation.
	must(t, h.st.CreateTask(ctx, &store.Task{
		ID: "t-audit", Source: "schedule", Title: "Audit fleet failures",
		Body: "Use template/continuous-audit.", Project: "sandbox",
	}))
	_, err := h.st.SaveFlow(ctx, &store.FlowVersion{Name: "f", Project: "sandbox", TaskID: "t-audit", YAML: header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`})
	must(t, err)
	r, err := h.e.CreateRun(ctx, "f", 0, "t-audit")
	must(t, err)
	h.ticks(3)
	v, err := h.st.LastVisit(ctx, r.ID)
	must(t, err)
	if v == nil || v.Node != audit || v.LaunchState != "launched" {
		t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(r.ID))
	}
	token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
	must(t, err)

	// The second payload estimates roughly 375 tokens: below the full cap,
	// but well above the remainder after the first reply reports usage.
	work := t.TempDir()
	pi := filepath.Join(work, "fake-pi")
	must(t, os.WriteFile(pi, []byte(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
    url = json.load(f)['providers']['ai-flow']['baseUrl']
def send(content):
    request = urllib.request.Request(url + '/chat/completions',
        data=json.dumps({'messages': [{'role': 'user', 'content': content}]}).encode(),
        headers={'Content-Type': 'application/json'})
    with urllib.request.urlopen(request, timeout=2) as response:
        return json.load(response)
used = send('start the audit')['usage']['prompt_tokens']
with open(result + '.before-second', 'x') as f:
    json.dump(used, f)
send('x' * 1450)
with open(result, 'w') as f:
    json.dump({'outcome': 'clean', 'summary': 'Audit completed', 'outputs': {}}, f)
`), 0o700))
	t.Setenv("AI_FLOW_PI", pi)
	t.Setenv(runner.EnvPodURL, srv.URL)
	t.Setenv(runner.EnvLaunchToken, token)
	t.Setenv(runner.EnvWorkDir, work)
	must(t, runner.Main(ctx))
	h.ticks(3)

	marker, err := os.ReadFile(filepath.Join(work, "flow", "result.json.before-second"))
	must(t, err)
	var observed int64
	must(t, json.Unmarshal(marker, &observed))
	r = h.run(r.ID)
	v, err = h.st.GetVisit(ctx, r.ID, v.Seq)
	must(t, err)
	t.Logf("ceiling=%d first_reply_input=%d recorded_input=%d dispatches=%d status=%s cause=%q", ceiling, observed, v.TokensIn, calls.Load(), r.Status, r.TerminalCause)
	if got := calls.Load(); got != 1 {
		t.Errorf("provider received %d dispatches; want only the fitting request to be dispatched", got)
	}
	if v.TokensIn != observed || v.TokensIn <= 0 || v.TokensIn >= ceiling {
		t.Errorf("visit recorded %d input tokens; want first reply usage %d, positive and below ceiling %d", v.TokensIn, observed, ceiling)
	}
	wantErr := fmt.Sprintf("%s: request exceeds remaining input-token budget (limit %d)", flow.LimitBudgetExceeded, ceiling)
	if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || v.Status != store.VisitError || v.Error != wantErr {
		t.Errorf("want terminal admission rejection %q: run=%s cause=%q visit=%s error=%q", wantErr, r.Status, r.TerminalCause, v.Status, v.Error)
	}
	var out map[string]any
	must(t, json.Unmarshal(v.Outputs, &out))
	want := map[string]any{"limit": flow.LimitBudgetExceeded, "step_id": audit, "input_token_limit": float64(ceiling)}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("want typed input-budget rejection %v, got %s", want, v.Outputs)
	}
}

func TestScheduledAuditTraceDispatchLimits(t *testing.T) {
	const audit = "sweep_audit"
	for _, limitKey := range []string{"model_call_limit", "input_token_limit"} {
		t.Run(limitKey, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			h := newHarness(t)
			h.ctx = ctx
			h.cfg.Env.Metrics.URL = ""
			h.cfg.Projects["sandbox"].Spec.Repo = ""

			mux := http.NewServeMux()
			provider := httptest.NewServer(mux)
			defer provider.Close()
			for name := range h.cfg.Env.LLM.Upstreams {
				h.cfg.Env.LLM.Upstreams[name] = config.Upstream{BaseURL: provider.URL}
			}
			signer := grant.New([]byte("test-signing-key"))
			srv := httptest.NewServer(broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
			defer srv.Close()
			h.cfg.Env.Server.PodURL = srv.URL

			// Seed the scheduler's task and the planner's saved template
			// invocation without overriding the catalog's dispatch limits.
			must(t, h.st.CreateTask(ctx, &store.Task{
				ID: "t-audit", Source: "schedule", Title: "Audit fleet failures",
				Body: "Use template/continuous-audit.", Project: "sandbox",
			}))
			_, err := h.st.SaveFlow(ctx, &store.FlowVersion{Name: "f", Project: "sandbox", TaskID: "t-audit", YAML: header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`})
			must(t, err)
			r, err := h.e.CreateRun(ctx, "f", 0, "t-audit")
			must(t, err)
			h.ticks(3)
			v, err := h.st.LastVisit(ctx, r.ID)
			must(t, err)
			if v == nil || v.Node != audit || v.LaunchState != "launched" {
				t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(r.ID))
			}
			res, err := h.e.Resolved(ctx, h.run(r.ID))
			must(t, err)
			limits := res.Nodes[audit].LLM.Limits
			if limits == nil || limits.ModelCalls == nil || *limits.ModelCalls <= 0 ||
				limits.InputTokens == nil || *limits.InputTokens <= 0 {
				t.Fatalf("resolved %s lacks explicit positive model-call and input-token caps", audit)
			}
			callCap, inputCap := *limits.ModelCalls, *limits.InputTokens
			wantCalls, wantLimit, wantUsed := callCap, callCap, callCap
			wantErr := fmt.Sprintf("budget_exceeded: model-call limit %d reached", callCap)
			if limitKey == "input_token_limit" {
				// Two replies exhaust recorded input while a call slot remains.
				wantCalls, wantLimit, wantUsed = 2, inputCap, inputCap
				if wantCalls >= callCap {
					t.Fatalf("input fixture needs two replies below the model-call cap %d", callCap)
				}
				wantErr = fmt.Sprintf("budget_exceeded: input-token limit %d reached", inputCap)
			}

			var calls atomic.Int32
			mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				call := calls.Add(1)
				in := 1
				if limitKey == "input_token_limit" {
					switch call {
					case 1:
						in = inputCap / 2
					case 2:
						in = inputCap - inputCap/2
					}
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, in)
			})
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
			must(t, err)

			work := t.TempDir()
			pi := filepath.Join(work, "fake-pi")
			must(t, os.WriteFile(pi, []byte(fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
    url = json.load(f)['providers']['ai-flow']['baseUrl']
request = urllib.request.Request(url + '/chat/completions',
    data=b'{"messages":[{"role":"user","content":"continue the audit"}]}',
    headers={'Content-Type': 'application/json'})
def dispatch():
    with urllib.request.urlopen(request, timeout=2) as response:
        return json.load(response)['usage']['prompt_tokens']
used = sum(dispatch() for _ in range(%d))
with open(result + '.boundary', 'x') as f:
    json.dump(used, f)
dispatch()
with open(result, 'w') as f:
    json.dump({'outcome': 'clean', 'summary': 'Audit completed', 'outputs': {}}, f)
`, wantCalls)), 0o700))
			t.Setenv("AI_FLOW_PI", pi)
			t.Setenv(runner.EnvPodURL, srv.URL)
			t.Setenv(runner.EnvLaunchToken, token)
			t.Setenv(runner.EnvWorkDir, work)
			must(t, runner.Main(ctx))
			h.ticks(3)

			marker, err := os.ReadFile(filepath.Join(work, "flow", "result.json.boundary"))
			must(t, err)
			if string(marker) != fmt.Sprint(wantUsed) {
				t.Errorf("input usage before boundary attempt = %s; want %d", marker, wantUsed)
			}
			gotCalls := int(calls.Load())
			if gotCalls != wantCalls {
				t.Errorf("fake provider call count after boundary attempt = %d; want unchanged at %d", gotCalls, wantCalls)
			}
			r = h.run(r.ID)
			v, err = h.st.GetVisit(ctx, r.ID, v.Seq)
			must(t, err)
			if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || v.Status != store.VisitError || v.Error != wantErr {
				t.Errorf("want %q: run=%s cause=%q visit=%s error=%q", wantErr, r.Status, r.TerminalCause, v.Status, v.Error)
			}
			var out map[string]any
			must(t, json.Unmarshal(v.Outputs, &out))
			want := map[string]any{"limit": flow.LimitBudgetExceeded, "step_id": audit, limitKey: float64(wantLimit)}
			if !reflect.DeepEqual(out, want) {
				t.Errorf("want typed budget result %v, got %s", want, v.Outputs)
			}
			t.Logf("effective caps: calls=%d input=%d; boundary attempt %d, provider calls=%d, result=%s", callCap, inputCap, wantCalls+1, gotCalls, v.Outputs)
		})
	}
}
