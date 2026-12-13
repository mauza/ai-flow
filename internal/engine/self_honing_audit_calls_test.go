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
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

func TestSelfHoningAuditCallCap(t *testing.T) {
	const (
		cap        = 16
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
		{"disk-pressure", "Report disk pressure", "Race compilation ran out of space on the build volume; verify runner storage."},
		{"quota-reset", "Report quota reset", "The harness reported a 40-minute reset; verify the recorded reset time."},
		{"stale-summary", "Refresh stale summary", "A report kept the old status; verify status reconciliation."},
	}
	for _, tc := range []struct {
		name           string
		work, upstream int
	}{
		{"exhausted", cap + 1, cap},
		{"under_cap", 3, 3},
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
				ID: "t-audit", Source: "schedule", Title: "Audit fleet failures", Body: brief, Project: "sandbox",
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
			if tc.work > cap {
				res, err := h.e.Resolved(h.ctx, h.run(r.ID))
				must(t, err)
				if limits := res.Nodes[audit].LLM.Limits; limits == nil || limits.ModelCalls == nil {
					t.Errorf("resolved %s model-call cap is unset; want %d", audit, cap)
				} else if *limits.ModelCalls != cap {
					t.Errorf("resolved %s model-call cap = %d; want %d", audit, *limits.ModelCalls, cap)
				}
			}

			signer := grant.New([]byte("test-signing-key"))
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
			must(t, err)
			mux := http.NewServeMux()
			var calls atomic.Int32
			mux.HandleFunc("POST /llm/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture evidence"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			})
			mux.Handle("/", broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
			srv := httptest.NewServer(mux)
			defer srv.Close()
			h.cfg.Env.Server.PodURL = srv.URL

			// Like TestAgentModelCallBudget, drive the real shim with a fake pi.
			// It asks for at most 17 calls even if the catalog has no cap.
			result, err := json.Marshal(map[string]any{
				"outcome": "proposed", "summary": "Audit fixture completed",
				"outputs": map[string]any{"proposals": proposals, "project_map": projectMap, "map_commit": mapCommit},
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
for i in range(1, %d + 1):
    with open(result + '.attempts', 'a') as f:
        f.write(str(i) + '\n')
    with urllib.request.urlopen(request, timeout=2) as response:
        response.read()
with open(result, 'w') as f:
    f.write(%q)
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
			if got := strings.Count(read("result.json.attempts"), "\n"); got != tc.work {
				t.Errorf("fake pi attempted %d requests; want %d", got, tc.work)
			}
			if got := strings.Count(read("result.json.invocations"), "\n"); got != 1 || len(h.l.launched) != 1 {
				t.Errorf("audit retried: harness invocations = %d, job launches = %d; want one each", got, len(h.l.launched))
			}
			if got := int(calls.Load()); got != tc.upstream {
				t.Errorf("audit dispatched %d upstream calls; want %d", got, tc.upstream)
			}
			v, err = h.st.GetVisit(h.ctx, r.ID, v.Seq)
			must(t, err)
			r = h.run(r.ID)
			if tc.work > cap {
				wantErr := fmt.Sprintf("budget_exceeded: model-call limit %d reached", cap)
				if v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr {
					t.Errorf("want exhaustion without a successful audit outcome: status=%s outcome=%q error=%q", v.Status, v.Outcome, v.Error)
				}
				var out map[string]any
				must(t, json.Unmarshal(v.Outputs, &out))
				if out["limit"] != flow.LimitBudgetExceeded || out["step_id"] != audit || out["model_call_limit"] != float64(cap) {
					t.Errorf("want typed exhaustion details, got %s", v.Outputs)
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
