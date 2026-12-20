package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

func TestAuditInvestigationInputTokenAdmission(t *testing.T) {
	const (
		audit    = "sweep_audit"
		ceiling  = 100
		observed = 60
	)
	h := newHarness(t)
	h.cfg.Env.Metrics.URL = ""
	h.cfg.Projects["sandbox"].Spec.Repo = ""
	h.cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits.InputTokens = new(ceiling)
	spawned := 0
	h.e.SetTaskCreator(func(_ context.Context, c engine.ChildTask) (string, bool, error) {
		spawned++
		return c.Key, true, nil
	})

	var requests, outbound [2][]byte
	for i, text := range []string{"Start audit", "Continue audit: " + strings.Repeat("x", 80)} {
		body := map[string]any{"messages": []map[string]string{{"role": "user", "content": text}}}
		var err error
		requests[i], err = json.Marshal(body)
		must(t, err)
		body["model"] = testModel
		outbound[i], err = json.Marshal(body)
		must(t, err)
	}
	firstEstimate, estimate := (len(outbound[0])+3)/4, (len(outbound[1])+3)/4
	remaining := ceiling - observed
	// The first estimate alone would leave room for both requests. The second
	// must fail admission because of observed usage, not the first estimate.
	if remaining <= 0 || estimate <= remaining || firstEstimate+estimate > ceiling {
		t.Fatalf("invalid fixture estimates %d and %d with ceiling %d and remainder %d", firstEstimate, estimate, ceiling, remaining)
	}

	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		raw, err := io.ReadAll(r.Body)
		if err != nil || i >= len(outbound) || r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || string(raw) != string(outbound[i]) {
			t.Errorf("unexpected provider request %d: %s %s %q (read: %v)", i+1, r.Method, r.URL.Path, raw, err)
			http.Error(w, "unexpected scripted request", http.StatusBadRequest)
			return
		}
		// A regression gets a successful reply to the second request too.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"continue"}}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, observed)
	}))
	defer provider.Close()
	model := h.cfg.Catalog.Models[testModel]
	h.cfg.Env.LLM.Upstreams[model.Upstream] = config.Upstream{BaseURL: provider.URL + "/v1"}

	must(t, h.st.CreateTask(h.ctx, &store.Task{
		ID: "t-audit", Source: "schedule", Title: "Audit fleet failures", Project: "sandbox",
		Body: "Use template/continuous-audit.\n\n## Fleet evidence (7d)\nThe test report omitted storage warnings.",
	}))
	_, err := h.st.SaveFlow(h.ctx, &store.FlowVersion{Name: "f", Project: "sandbox", TaskID: "t-audit", YAML: header + `  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: ` + testModel + `
      next: { created: $success, clean: $success }
`})
	must(t, err)
	run, err := h.e.CreateRun(h.ctx, "f", 0, "")
	must(t, err)
	for range 3 {
		h.e.Tick(h.ctx)
	}
	v, err := h.st.LastVisit(h.ctx, run.ID)
	must(t, err)
	if v == nil || v.Node != audit || v.LaunchState != "launched" {
		t.Fatalf("expected launched %s, got %+v (path: %s)", audit, v, h.path(run.ID))
	}
	res, err := h.e.Resolved(h.ctx, h.run(run.ID))
	must(t, err)
	n := res.Nodes[audit]
	if n == nil || n.Type != flow.TypeAgent || n.Harness != "pi" || n.LLM == nil || n.LLM.Model != testModel || len(n.LLM.Fallbacks) != 0 {
		t.Fatalf("expected a pi agent using only the scripted model, got %+v", n)
	}
	limits := n.LLM.Limits
	if limits == nil || limits.InputTokens == nil || *limits.InputTokens != ceiling || limits.ModelCalls == nil || *limits.ModelCalls <= len(requests) {
		t.Fatalf("expected input ceiling %d and a call cap above %d attempts, got %+v", ceiling, len(requests), limits)
	}

	signer := grant.New([]byte("test-signing-key"))
	token, err := signer.Mint(grant.Claims{Kind: "launch", Run: run.ID, Seq: v.Seq}, time.Minute)
	must(t, err)
	srv := httptest.NewServer(broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler())
	defer srv.Close()
	h.cfg.Env.Server.PodURL = srv.URL

	work := t.TempDir()
	pi := filepath.Join(work, "fake-pi")
	must(t, os.WriteFile(pi, []byte(fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request
result = os.environ['AI_FLOW_RESULT']
with open(os.path.join(os.environ['PI_CODING_AGENT_DIR'], 'models.json')) as f:
    url = json.load(f)['providers']['ai-flow']['baseUrl'] + '/chat/completions'
with open(result + '.attempts', 'x') as attempts:
    for body in [%q, %q]:
        attempts.write('offered\n')
        attempts.flush()
        req = urllib.request.Request(url, data=body.encode(), headers={'Content-Type': 'application/json'})
        with urllib.request.urlopen(req, timeout=2) as response:
            assert json.load(response)['usage']['prompt_tokens'] == %d
with open(result, 'w') as f:
    json.dump({'outcome': 'proposed', 'summary': 'Audit completed', 'outputs': {'proposals': [
        {'key': 'storage-warning', 'title': 'Report low storage', 'body': 'Warn before test compilation runs out of space.'}
    ]}}, f)
`, requests[0], requests[1], observed)), 0o700))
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
	if string(attempts) != "offered\noffered\n" {
		t.Fatalf("expected two requests offered to the shim, got %q", attempts)
	}
	v, err = h.st.GetVisit(h.ctx, run.ID, v.Seq)
	must(t, err)
	run = h.run(run.ID)
	dispatched := calls.Load()
	t.Logf("first_estimate=%d second_estimate=%d remaining=%d provider_calls=%d model_call_limit=%d recorded_input=%d terminal_cause=%q node=%s spawned=%d",
		firstEstimate, estimate, remaining, dispatched, *limits.ModelCalls, v.TokensIn, run.TerminalCause, v.Node, spawned)
	if dispatched != 1 {
		t.Fatalf("scripted provider received %d calls; want only the first request", dispatched)
	}
	if v.TokensIn != observed || v.LLMCalls != 1 {
		t.Errorf("recorded input/calls = %d/%d; want %d/1", v.TokensIn, v.LLMCalls, observed)
	}
	if run.Status != store.RunFailed || run.TerminalCause != flow.LimitBudgetExceeded || spawned != 0 || len(h.l.launched) != 1 {
		t.Errorf("want terminal budget failure without retry or follow-up: status=%s cause=%q launches=%d spawned=%d", run.Status, run.TerminalCause, len(h.l.launched), spawned)
	}
	var out map[string]any
	must(t, json.Unmarshal(v.Outputs, &out))
	want := map[string]any{"limit": flow.LimitBudgetExceeded, "input_token_limit": float64(ceiling), "step_id": audit}
	wantErr := fmt.Sprintf("budget_exceeded: request exceeds remaining input-token budget (limit %d)", ceiling)
	if v.Status != store.VisitError || v.Outcome != "" || v.Error != wantErr || !reflect.DeepEqual(out, want) {
		t.Errorf("want typed input-budget stop %v, got status=%s outcome=%q error=%q outputs=%s", want, v.Status, v.Outcome, v.Error, v.Outputs)
	}
}
