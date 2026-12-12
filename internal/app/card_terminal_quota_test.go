package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/objstore"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

const quotaFailFlow = quotaFlow + `      llm:
        on_limit:
          quota_exhausted: {action: fail}
`

func TestTerminalLLMQuotaCostsNoCardAttempt(t *testing.T) {
	a, run, execute := startCardAttempt(t, quotaFailFlow, http.StatusTooManyRequests,
		`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	v := execute("ask")
	assertQuotaVisit(t, v)
	assertCardAttempts(t, a, run.ID, "ask: "+flow.LimitQuotaExhausted+":", flow.LimitQuotaExhausted, 0)
}

func TestRecoveredQuotaThenNonQuotaFailureCostsOneCardAttempt(t *testing.T) {
	agy := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(agy, []byte(`#!/bin/sh
printf '%s\n' 'AGY_ERROR: {"short_error":"Individual quota reached","status":"RESOURCE_EXHAUSTED","error_code":429}' >&2
exit 3
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_FLOW_AGY", agy)
	t.Setenv("ANTIGRAVITY_OAUTH_TOKEN", `{"token":"dummy"}`)
	src := strings.Replace(quotaFailFlow, "start: ask\n  nodes:", `start: agent
  nodes:
    agent:
      type: agent
      harness: antigravity
      model: test-fallback
      prompt: Review the change.
      outcomes: [done]
      next: {done: ask}
      llm:
        on_limit:
          quota_exhausted: {action: fail}`, 1)
	src = strings.Replace(src, "outcomes: [ok]\n      next: {ok: $success}",
		"outcomes: [rejected]\n      next: {rejected: $fail}", 1)
	a, run, execute := startCardAttempt(t, src, http.StatusOK,
		`data: {"choices":[{"index":0,"delta":{"content":"{\"outcome\":\"rejected\",\"summary\":\"Acceptance check rejected the change\",\"outputs\":{}}"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
			"data: [DONE]\n\n")
	first := execute("agent")
	assertQuotaVisit(t, first)
	assertCardAttempts(t, a, run.ID, "agent: "+flow.LimitQuotaExhausted+":", flow.LimitQuotaExhausted, 0)

	resumed, err := a.Engine.Resume(t.Context(), run.ID, "ask", "Quota failure recovered", "test")
	if err != nil || resumed.Status != store.RunRunning || resumed.Resumes != 1 || resumed.TerminalCause != "" {
		t.Fatalf("want same run resumed at ask: %+v, %v", resumed, err)
	}
	last := execute("ask")
	// The final visit completed normally but took $fail; the earlier errored
	// visit stays in history and must not determine this terminal failure.
	if last.Seq <= first.Seq || last.Status != store.VisitSucceeded || last.Outcome != "rejected" || last.Error != "" {
		t.Fatalf("want completed non-quota visit routing to $fail: %+v", last)
	}
	assertCardAttempts(t, a, run.ID, "ask \u2192 rejected: Acceptance check rejected the change", "other", 1)
}

func TestLLMQuotaOutcomeUsesTerminalEdge(t *testing.T) {
	for _, tc := range []struct {
		target, cause string
		attempts      int
	}{
		{"$fail", flow.LimitQuotaExhausted, 0},
		{"reject", "other", 1},
	} {
		t.Run(tc.target, func(t *testing.T) {
			src := strings.Replace(quotaFlow, "next: {ok: $success}", "next: {ok: $success, limit: "+tc.target+"}", 1) + `      llm:
        on_limit:
          quota_exhausted: {action: outcome}
`
			if tc.target == "reject" {
				src += `    reject:
      type: gate
      outcomes: [stop]
      next: {stop: $fail}
`
			}
			a, run, execute := startCardAttempt(t, src, http.StatusTooManyRequests,
				`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
			v := execute("ask")
			if v.Status != store.VisitSucceeded || v.Outcome != flow.OutcomeLimit {
				t.Fatalf("want a routed limit outcome: %+v", v)
			}
			prefix := "ask \u2192 limit:"
			if tc.target == "reject" {
				gate, err := a.Store.LastVisit(t.Context(), run.ID)
				if err != nil || gate.Node != "reject" || gate.Status != store.VisitWaiting {
					t.Fatalf("want quota outcome to reach the gate: %+v, %v", gate, err)
				}
				if err := a.Engine.Decide(t.Context(), run.ID, gate.Seq, "stop", "test", ""); err != nil {
					t.Fatal(err)
				}
				prefix = "reject \u2192 stop:"
			}
			assertCardAttempts(t, a, run.ID, prefix, tc.cause, tc.attempts)
		})
	}
}

func TestLegacyQuotaLookingFailureCostsOneCardAttempt(t *testing.T) {
	a, run, execute := startCardAttempt(t, quotaFailFlow, http.StatusTooManyRequests,
		`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	assertQuotaVisit(t, execute("ask"))
	// Simulate a terminal row written before terminal causes were recorded.
	if err := a.Store.UpdateRun(t.Context(), run.ID, map[string]any{"terminal_cause": ""}); err != nil {
		t.Fatal(err)
	}
	assertCardAttempts(t, a, run.ID, "ask: "+flow.LimitQuotaExhausted+":", "", 1)
}

func TestTerminalLLMRateLimitDoesNotCostCardAttempt(t *testing.T) {
	src := quotaFlow + `      llm:
        on_limit:
          rate_limited: {action: fail}
`
	a, run, execute := startCardAttempt(t, src, http.StatusTooManyRequests,
		`{"error":{"code":"rate_limit_exceeded","message":"Too many requests"}}`)
	v := execute("ask")
	if v.Status != store.VisitError {
		t.Fatalf("want a rate limit error, got %+v", v)
	}
	assertCardAttempts(t, a, run.ID, "ask: "+flow.LimitRateLimited+":", flow.LimitRateLimited, 0)
}

func TestLegacyOverloadRunErrorDoesNotCostCardAttempt(t *testing.T) {
	src := quotaFlow + `      llm:
        on_limit:
          rate_limited: {action: fail}
`
	a, run, execute := startCardAttempt(t, src, http.StatusInternalServerError,
		`{"error":{"message":"litellm.BadRequestError: invalid tool schema"}}`)
	_ = execute("ask")
	// Simulate an already-recorded pre-fix harness failure caused by upstream overload.
	if err := a.Store.UpdateRun(t.Context(), run.ID, map[string]any{
		"terminal_cause": "harness",
		"error":          "locate_seam: agent finished without calling flow_finish (last model reply ended with error: 500 litellm.MidStreamFallbackError: ChatgptException - Our servers are currently overloaded. Please try again later.)",
	}); err != nil {
		t.Fatal(err)
	}
	assertCardAttempts(t, a, run.ID, "locate_seam:", "harness", 0)
}

func startCardAttempt(t *testing.T, src string, status int, body string) (*App, *store.Run, func(string) *store.Visit) {
	t.Helper()
	ctx := t.Context()
	a, _ := newQuotaStartApp(t)
	a.Cfg.Projects["sandbox"].Spec.Repo = ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected provider request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		contentType := "application/json"
		if status == http.StatusOK {
			contentType = "text/event-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(upstream.Close)
	a.Cfg.Env.LLM.Upstreams[heldUpstream] = config.Upstream{BaseURL: upstream.URL + "/v1"}
	a.Cfg.Env.LLM.Upstreams[fallbackUpstream] = config.Upstream{Type: config.UpstreamAntigravity}

	obj, err := objstore.New(ctx, config.ObjectStore{}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	signer := grant.New([]byte("test-signing-key"))
	pod := httptest.NewServer(broker.New(a.Cfg, a.Store, a.Engine, signer, obj, a.Hub, nil, nil).Handler())
	t.Cleanup(pod.Close)
	a.Cfg.Env.Server.PodURL = pod.URL
	t.Setenv(runner.EnvPodURL, pod.URL)

	fv := saveQuotaFlow(t, a, src)
	task := &store.Task{ID: "card-task", Source: "schedule", Project: "sandbox", Title: "Review card", FlowName: fv.Name, Status: store.TaskFlowReady}
	if err := a.Store.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SetKV(ctx, kvScope(task.Project, "attempts", task.ID), `{"kind":"task","id":"card","tasks":["card"]}`); err != nil {
		t.Fatal(err)
	}
	run, err := a.Engine.CreateRun(ctx, fv.Name, fv.Version, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	return a, run, func(node string) *store.Visit {
		t.Helper()
		a.Engine.Tick(ctx)
		v, err := a.Store.LastVisit(ctx, run.ID)
		if err != nil || v.Node != node || v.JobName == "" {
			t.Fatalf("want launched visit for %s: %+v, %v", node, v, err)
		}
		token, err := signer.Mint(grant.Claims{Kind: "launch", Run: run.ID, Seq: v.Seq}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv(runner.EnvLaunchToken, token)
		t.Setenv(runner.EnvWorkDir, t.TempDir())
		if err := runner.Main(ctx); err != nil {
			t.Fatalf("execute %s: %v", node, err)
		}
		v, err = a.Store.GetVisit(ctx, run.ID, v.Seq)
		if err != nil {
			t.Fatal(err)
		}
		a.Engine.Tick(ctx)
		return v
	}
}

func assertQuotaVisit(t *testing.T, v *store.Visit) {
	t.Helper()
	if v.Status != store.VisitError || !strings.HasPrefix(v.Error, flow.LimitQuotaExhausted+": ") {
		t.Fatalf("want a persisted provider quota error: %+v", v)
	}
	var out struct{ Limit string }
	if err := json.Unmarshal(v.Outputs, &out); err != nil || out.Limit != flow.LimitQuotaExhausted {
		t.Errorf("%s visit: want typed quota_exhausted output, got %s (%v)", v.Node, v.Outputs, err)
	}
}

func assertCardAttempts(t *testing.T, a *App, runID, errorPrefix, cause string, want int) {
	t.Helper()
	works, err := a.MapWorks(t.Context(), "sandbox", "attempts")
	if err != nil || len(works) != 1 {
		t.Fatalf("want one scheduled card's work: got %d entries, %v", len(works), err)
	}
	w := works[0]
	if w.Run == nil || w.Run.ID != runID || w.Run.Status != store.RunFailed || w.Task.Status != store.TaskFailed || !strings.HasPrefix(w.Run.Error, errorPrefix) {
		t.Fatalf("want terminal failure %q, got run=%+v task=%+v", errorPrefix, w.Run, w.Task)
	}
	if w.Run.TerminalCause != cause {
		t.Errorf("terminal cause = %q, want %q", w.Run.TerminalCause, cause)
	}
	// Make this failure old enough to retry without sleeping or updating timestamps.
	for _, cap := range []int{1, 2} {
		handled, _, failed := cardHistory(works, cap, w.Task.UpdatedAt)
		if failed["card"] != w {
			t.Fatal("expected the failed run to remain available as retry context")
		}
		if handled["card"] != (want >= cap) {
			t.Errorf("want %d card attempts: at cap %d, handled=%v, want %v (quota_limited=%v)", want, cap, handled["card"], want >= cap, w.QuotaLimited)
		}
	}
}
