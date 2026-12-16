package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

func TestAuditRetryUsageAccounting(t *testing.T) {
	// runLLM owns the shim's counters. Bracket each exact charged total:
	// a cap at the total must stop; one more token must admit the next call.
	for _, tc := range []struct {
		cap, dispatches int
	}{
		{12, 1}, {13, 2},
		{29, 2}, {30, 3},
		{48, 3}, {49, 4},
	} {
		t.Run(fmt.Sprintf("cap_%d", tc.cap), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			const audit = "sweep_audit"
			inputs := [...]int{12, 17, 19, 12} // Three interruptions, then a valid reply.
			var mu sync.Mutex
			var sequence []string
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				calls++
				call := calls
				sequence = append(sequence, fmt.Sprintf("dispatch %d", call))
				mu.Unlock()
				if call > tc.dispatches {
					t.Errorf("unexpected provider dispatch %d with input cap %d", call, tc.cap)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var body struct {
					Model  string
					Stream bool
				}
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil ||
					req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" || !body.Stream || body.Model != "fake" {
					t.Errorf("unexpected provider request: %s %s %+v (decode: %v)", req.Method, req.URL.Path, body, err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				tail := strings.Replace(streamStopUsage, `"prompt_tokens":12`, fmt.Sprintf(`"prompt_tokens":%d`, inputs[call-1]), 1)
				if call < len(inputs) {
					tail += `data: {"choices":` // An unterminated event is retryable.
				} else {
					tail += "data: [DONE]\r\n\r\n"
				}
				writeCompletionStream(w, structuredReply, tail)
			}))
			defer server.Close()
			defer func(d func(int) time.Duration) { streamRetryDelay = d }(streamRetryDelay)
			streamRetryDelay = func(n int) time.Duration {
				mu.Lock()
				sequence = append(sequence, fmt.Sprintf("retry %d", n))
				mu.Unlock()
				if n >= len(inputs) {
					t.Errorf("unexpected retry %d", n)
					cancel()
				}
				return 0
			}
			r := runtimeRunner(t)
			r.b.Node, r.b.Outcomes = audit, []string{"done", flow.OutcomeLimit}
			r.b.LLM = &protocol.LLMAccess{BaseURL: server.URL + "/v1", Models: []protocol.ModelInfo{{Name: "fake"}},
				Config: &flow.LLMConfig{
					Limits:  &flow.Limits{InputTokens: new(tc.cap)},
					OnLimit: map[string]*flow.OnLimit{flow.LimitBudgetExceeded: {Action: flow.ActOutcome}},
				}}
			res := r.runLLM(ctx)
			var want []string
			for i := 1; i <= tc.dispatches; i++ {
				if i > 1 {
					want = append(want, fmt.Sprintf("retry %d", i-1))
				}
				want = append(want, fmt.Sprintf("dispatch %d", i))
			}
			mu.Lock()
			if !slices.Equal(sequence, want) {
				t.Errorf("input accounting at cap %d: got sequence %v, want %v", tc.cap, sequence, want)
			}
			mu.Unlock()
			if tc.dispatches == len(inputs) {
				if res.Error != "" || res.Outcome != "done" || res.Outputs["verified"] != true {
					t.Errorf("retry below input cap %d should complete, got %+v", tc.cap, res)
				}
			} else if res.Error != "" || res.Outcome != flow.OutcomeLimit ||
				res.Outputs["limit"] != flow.LimitBudgetExceeded || res.Outputs["input_token_limit"] != tc.cap || res.Outputs["step_id"] != audit {
				t.Errorf("expected typed input accounting stop at cap %d, got %+v", tc.cap, res)
			}
		})
	}
}
