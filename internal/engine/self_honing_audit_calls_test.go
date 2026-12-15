package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestSelfHoningAuditCallBoundFixture(t *testing.T) {
	const (
		wantCap     = 16
		fakeCeiling = 17 // Independent of the catalog cap.
		audit       = "sweep_audit"
		projectMap  = "SQLite takes an exclusive lock before enabling WAL."
		mapCommit   = "abc1234"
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
	for _, tc := range []struct {
		name           string
		work, upstream int
	}{
		{"exhausted", wantCap + 1, wantCap},
		{"completed", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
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

			// Reserve the final candidate for request tc.work: request 3 on
			// completion, request 17 (which must not reach the provider) on exhaustion.
			// The intervening null replies represent tracing without new evidence.
			replies := make([]*candidate, tc.work)
			for i := range proposals[:len(proposals)-1] {
				replies[i] = &proposals[i]
			}
			replies[tc.work-1] = &proposals[len(proposals)-1]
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
				if call > fakeCeiling || call > len(contents) {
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

			// Fake pi drives the real shim and builds the result from the replies.
			result, err := json.Marshal(map[string]any{
				"outcome": "proposed", "summary": "Audit fixture completed",
				"outputs": map[string]any{"project_map": projectMap, "map_commit": mapCommit},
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
        if len(proposals) == %d:
            if i != %d:
                raise SystemExit(f'fixture script completed at unexpected request {i}')
            break
else:
    raise SystemExit('fixture call ceiling reached without evidence')
completed = json.loads(%q)
completed['outputs']['proposals'] = proposals
with open(result, 'w') as f:
    json.dump(completed, f)
`, fakeCeiling, len(proposals), tc.work, string(result))), 0o700))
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
			t.Logf("attempted=%d fake_model_calls=%d configured_cap=%d fake_ceiling=%d stop=%q visit_error=%q", attempts, dispatched, cap, fakeCeiling, stop, v.Error)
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

			if r.Status != store.RunSucceeded || v.Status != store.VisitSucceeded || v.Outcome != "proposed" {
				t.Fatalf("under-cap audit did not complete: run=%s visit=%s outcome=%q error=%q (path: %s)", r.Status, v.Status, v.Outcome, v.Error, h.path(r.ID))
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
		{"template", "template/continuous-audit", "sweep_audit", "created: $success, clean: $success", new(100_000)},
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
	const ceiling = 100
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
			testAuditInvestigationDispatch(t, tc.limit, [3]int{40, tc.total - 40, 1}, tc.wantDispatches)
		})
	}
}

func TestAuditInvestigationInputTokenBudget(t *testing.T) {
	const ceiling = 100
	// Both cases attempt a third call; only the below-ceiling case admits it.
	t.Run("at_ceiling", func(t *testing.T) {
		testAuditInvestigationDispatch(t, new(ceiling), [3]int{40, 60, 1}, 2)
	})
	t.Run("below_ceiling", func(t *testing.T) {
		testAuditInvestigationDispatch(t, new(ceiling), [3]int{40, 58, 1}, 3)
	})
}

func testAuditInvestigationDispatch(t *testing.T, limit *int, prompts [3]int, wantDispatches int) {
	t.Helper()
	const (
		audit        = "sweep_audit"
		fakeCeiling  = 3 // Independent of the audit's configured limits.
		outputTokens = 150
	)
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h.ctx = ctx
	h.cfg.Env.Metrics.URL = ""
	h.cfg.Projects["sandbox"].Spec.Repo = ""
	h.cfg.Projects["sandbox"].Spec.Budget = nil

	// Keep the real broker usage accounting, but make its only upstream local.
	var calls atomic.Int32
	providerMux := http.NewServeMux()
	providerMux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		call := int(calls.Add(1))
		if call > fakeCeiling {
			http.Error(w, "fixture script exhausted", http.StatusBadRequest)
			return
		}
		prompt := prompts[call-1]
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, prompt, outputTokens, prompt)
	})
	provider := httptest.NewServer(providerMux)
	defer provider.Close()
	model := h.cfg.Catalog.Models[testModel]
	model.InputPer1M, model.OutputPer1M = 0, 0
	h.cfg.Env.LLM.Upstreams = map[string]config.Upstream{model.Upstream: {BaseURL: provider.URL}}

	// Override the shipped ceiling to exercise the dispatch boundary and opt-out.
	h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.InputTokens = limit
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
	if l == nil || !reflect.DeepEqual(l.InputTokens, limit) ||
		l.ModelCalls == nil || *l.ModelCalls < fakeCeiling ||
		(l.Turns > 0 && l.Turns < fakeCeiling) ||
		(l.Tokens > 0 && l.Tokens < fakeCeiling*outputTokens) {
		t.Fatalf("expected fixture input ceiling with other limits allowing the whole script; got %+v", l)
	}

	signer := grant.New([]byte("test-signing-key"))
	token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
	must(t, err)
	srv := httptest.NewServer(broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
	defer srv.Close()
	h.cfg.Env.Server.PodURL = srv.URL

	work := t.TempDir()
	pi := filepath.Join(work, "fake-pi")
	must(t, os.WriteFile(pi, []byte(fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(result + '.attempts', 'x') as attempts:
    with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
        url = json.load(f)['providers']['ai-flow']['baseUrl']
    request = urllib.request.Request(url + '/chat/completions',
        data=b'{"messages":[{"role":"user","content":"continue the audit"}]}',
        headers={'Content-Type': 'application/json'})
    used = 0
    for _ in range(%d):
        attempts.write(str(used) + '\n')
        attempts.flush()
        with urllib.request.urlopen(request, timeout=2) as response:
            used += json.load(response)['usage']['prompt_tokens']
with open(result, 'w') as f:
    json.dump({'outcome': 'proposed', 'summary': 'Audit completed', 'outputs': {'proposals': [
        {'key': 'disk-pressure', 'title': 'Report disk pressure', 'body': 'Report storage warnings before race compilation runs out of space.'}
    ]}}, f)
`, fakeCeiling)), 0o700))
	t.Setenv("AI_FLOW_PI", pi)
	t.Setenv(runner.EnvPodURL, srv.URL)
	t.Setenv(runner.EnvLaunchToken, token)
	t.Setenv(runner.EnvWorkDir, work)
	must(t, runner.Main(ctx))
	for range 3 {
		h.e.Tick(h.ctx)
	}

	attempts, err := os.ReadFile(filepath.Join(work, "flow", "result.json.attempts"))
	must(t, err)
	wantAttempts := fmt.Sprintf("0\n%d\n%d\n", prompts[0], prompts[0]+prompts[1])
	must(t, ctx.Err())
	if string(attempts) != wantAttempts {
		t.Fatalf("audit attempts at cumulative input usage = %q; want %q", attempts, wantAttempts)
	}
	r = h.run(r.ID)
	v, err = h.st.GetVisit(h.ctx, r.ID, v.Seq)
	must(t, err)
	gotCalls := int(calls.Load())
	t.Logf("attempted=%d dispatched=%d accounted_input=%d status=%s terminal_cause=%q", fakeCeiling, gotCalls, v.TokensIn, r.Status, r.TerminalCause)
	if gotCalls != wantDispatches {
		t.Errorf("fake provider received %d requests; want %d (the scripted follow-up must not dispatch once the input budget is exhausted)", gotCalls, wantDispatches)
	}
	var wantInput int64
	for _, prompt := range prompts[:wantDispatches] {
		wantInput += int64(prompt)
	}
	if v.TokensIn != wantInput {
		t.Errorf("accounted input tokens = %d; want %d", v.TokensIn, wantInput)
	}
	if wantDispatches == fakeCeiling {
		if r.Status != store.RunSucceeded || v.Status != store.VisitSucceeded || v.Outcome != "proposed" || spawned != 1 {
			t.Errorf("audit with budget remaining did not complete: status=%s visit=%s outcome=%q error=%q spawned=%d", r.Status, v.Status, v.Outcome, v.Error, spawned)
		}
		return
	}
	if r.Status != store.RunFailed || r.TerminalCause != flow.LimitBudgetExceeded || spawned != 0 || len(h.l.launched) != 1 {
		t.Errorf("want terminal budget failure without retries or follow-up work: status=%s cause=%q launches=%d spawned=%d", r.Status, r.TerminalCause, len(h.l.launched), spawned)
	}
	wantErr := fmt.Sprintf("budget_exceeded: input-token limit %d reached", *limit)
	if v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr {
		t.Errorf("want deterministic exhaustion: status=%s outcome=%q error=%q", v.Status, v.Outcome, v.Error)
	}
	var out map[string]any
	must(t, json.Unmarshal(v.Outputs, &out))
	want := map[string]any{"limit": flow.LimitBudgetExceeded, "step_id": audit, "input_token_limit": float64(*limit)}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("want typed exhaustion details %v, got %s", want, v.Outputs)
	}
}
