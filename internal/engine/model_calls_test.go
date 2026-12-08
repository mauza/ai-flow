package engine_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/protocol"
	"github.com/mauza/ai-flow/internal/store"
)

func TestSavedFlowModelCallCapReachesRunner(t *testing.T) {
	for _, tc := range []struct {
		name, kind, limits string
		want               *int
	}{
		{"legacy", "agent", "tokens: 12345, turns: 10", nil},
		{"opted_in", "agent", "tokens: 12345, turns: 10, model_calls: 6", new(6)},
		{"llm_legacy", "llm", "tokens: 12345, turns: 10", nil},
		{"llm_opted_in", "llm", "tokens: 12345, turns: 10, model_calls: 6", new(6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			src := strings.Replace(resumeFlow, "type: agent", "type: "+tc.kind, 1)
			src = strings.Replace(src, "      prompt: fix it", "      prompt: fix it\n      llm: {limits: {"+tc.limits+"}}", 1)
			id := h.flow(src) // save, admit, snapshot, and launch the step
			v, err := h.st.LastVisit(h.ctx, id)
			must(t, err)
			if v == nil || v.Node != "fix" {
				t.Fatalf("expected a launched fix node, got %+v", v)
			}
			signer := grant.New([]byte("test-signing-key"))
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: id, Seq: v.Seq}, time.Minute)
			must(t, err)
			handler := broker.New(h.cfg, h.st, h.e, signer, nil, hub.New(), nil, nil).Handler()
			req := httptest.NewRequest(http.MethodPost, "/v1/exchange", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("exchange status %d: %s", resp.Code, resp.Body)
			}
			if got := strings.Contains(resp.Body.String(), `"model_calls"`); got != (tc.want != nil) {
				t.Fatalf("unexpected model_calls presence in runner payload: %s", resp.Body)
			}
			var bundle protocol.Bundle // the same wire type decoded by Runner.exchange
			must(t, json.Unmarshal(resp.Body.Bytes(), &bundle))
			if bundle.LLM == nil || bundle.LLM.Config == nil || bundle.LLM.Config.Limits == nil {
				t.Fatal("missing model limits in runner bundle")
			}
			limits := bundle.LLM.Config.Limits
			if limits.Tokens != 12345 || limits.Turns != 10 {
				t.Fatalf("legacy limits changed in transport: %+v", limits)
			}
			if tc.want != nil && (limits.ModelCalls == nil || *limits.ModelCalls != *tc.want) {
				t.Fatalf("runner model-call cap not set to %d: %+v", *tc.want, limits)
			}
			if tc.kind != "llm" || tc.want == nil {
				return
			}

			// Record the exhausted runner result and verify the persisted details
			// stay separate from the bounded metric cause.
			message := fmt.Sprintf("budget_exceeded: model-call limit %d reached", *tc.want)
			raw, err := json.Marshal(protocol.Result{Error: message, Outputs: map[string]any{
				"limit": flow.LimitBudgetExceeded, "step_id": bundle.Node, "model_call_limit": *tc.want,
			}})
			must(t, err)
			req = httptest.NewRequest(http.MethodPost, "/v1/result", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+bundle.Grant)
			resp = httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusOK {
				t.Fatalf("result status %d: %s", resp.Code, resp.Body)
			}
			h.e.Tick(h.ctx)
			if run := h.run(id); run.Status != store.RunFailed || run.TerminalCause != flow.LimitBudgetExceeded || run.Error != "fix: "+message {
				t.Fatalf("missing terminal budget failure: %+v", run)
			}
			v, err = h.st.LastVisit(h.ctx, id)
			must(t, err)
			var out map[string]any
			must(t, json.Unmarshal(v.Outputs, &out))
			if out["step_id"] != "fix" || out["model_call_limit"] != float64(*tc.want) {
				t.Fatalf("missing persisted budget details: %s", v.Outputs)
			}
			metrics, err := h.st.RunMetrics(h.ctx)
			must(t, err)
			if len(metrics.Finishes) != 1 || metrics.Finishes[0].Cause != "limit" {
				t.Fatalf("expected bounded metric cause, got %+v", metrics.Finishes)
			}
		})
	}
}
