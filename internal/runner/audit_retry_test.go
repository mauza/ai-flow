package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

func TestAuditDispatchInputReservation(t *testing.T) {
	const (
		audit   = "sweep_audit"
		prompt  = "Review the audit evidence."
		wire    = `{"messages":[{"content":"Review the audit evidence.","role":"user"}],"model":"fake","stream":false}`
		charged = 40
		next    = 7
		// Round up the full outbound JSON byte count, including history and
		// schemas when present. This is not a tokenizer or an upper bound on
		// provider usage: an admitted call can report more than its estimate.
		estimate = (len(wire) + 3) / 4
	)
	for _, tc := range []struct {
		name  string
		delta int
	}{
		{"estimate_minus_one", -1},
		{"exact_estimate", 0},
		{"estimate_plus_one", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			remaining := estimate + tc.delta
			ceiling := charged + remaining
			s := NewShim(&protocol.LLMAccess{
				BaseURL: "http://provider.invalid/v1",
				Models:  []protocol.ModelInfo{{Name: "fake"}},
				Config: &flow.LLMConfig{
					Limits:  &flow.Limits{InputTokens: new(ceiling)},
					OnLimit: map[string]*flow.OnLimit{flow.LimitBudgetExceeded: {Action: flow.ActOutcome}},
				},
			}, "")
			// The second response succeeds even in the rejection case, so an
			// admission regression cannot be masked by a provider error.
			script := [...]int{charged, next}
			invocations := 0
			s.client.Transport = runtimeTransport(func(req *http.Request) (*http.Response, error) {
				invocations++
				defer req.Body.Close()
				if invocations > len(script) {
					return nil, fmt.Errorf("unexpected provider invocation %d", invocations)
				}
				raw, err := io.ReadAll(req.Body)
				if err != nil || string(raw) != wire || req.Method != http.MethodPost || req.URL.Path != "/v1/chat/completions" {
					return nil, fmt.Errorf("unexpected provider request: %s %s %q (read: %v)", req.Method, req.URL.Path, raw, err)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(
					`{"choices":[{"message":{"content":"audit complete"}}],"usage":{"prompt_tokens":%d}}`, script[invocations-1],
				)))}, nil
			})
			complete := func() (map[string]any, error) {
				return s.Complete(ctx, map[string]any{"messages": []any{map[string]any{"role": "user", "content": prompt}}})
			}
			if _, err := complete(); err != nil {
				t.Fatalf("initial request failed: %v", err)
			}
			if in, _, _ := s.Usage(); invocations != 1 || in != charged {
				t.Fatalf("initial request: got %d provider invocations and %d observed input, want 1 and %d", invocations, in, charged)
			}

			before := invocations
			reply, err := complete()
			if tc.delta < 0 {
				if got := invocations - before; got != 0 {
					t.Fatalf("over-budget request dispatched: got %d provider invocations, want 0 (estimate %d, remaining %d)", got, estimate, remaining)
				}
				st := s.StopInfo()
				if st == nil || err == nil || reply != nil {
					t.Fatalf("expected budget rejection, got stop %+v, reply %v, error %v", st, reply, err)
				}
				if res := st.result(audit); res.Error != "" || res.Outcome != flow.OutcomeLimit ||
					res.Outputs["limit"] != flow.LimitBudgetExceeded || res.Outputs["input_token_limit"] != ceiling || res.Outputs["step_id"] != audit {
					t.Errorf("expected typed input budget stop for %s at cap %d, got %+v", audit, ceiling, res)
				}
				if in, _, _ := s.Usage(); in != charged {
					t.Errorf("rejected request changed observed input: got %d, want %d", in, charged)
				}
				return
			}
			if got := invocations - before; got != 1 || err != nil || messageContent(reply) != "audit complete" {
				t.Fatalf("admitted request should dispatch once and complete, got %d invocations, reply %v, error %v", got, reply, err)
			}
			if in, _, _ := s.Usage(); in != charged+next {
				t.Errorf("admitted request recorded %d total input, want %d", in, charged+next)
			}
		})
	}
}

func TestAuditInputBudgetRetryBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const (
		audit   = "sweep_audit"
		ceiling = 100 + 160 // Interrupted stream plus the successful retry's final usage.
	)
	const done = "data: [DONE]\r\n\r\n"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch requests.Add(1) {
		case 1:
			tail := strings.Replace(streamStopUsage, `"prompt_tokens":12`, `"prompt_tokens":100`, 1)
			writeCompletionStream(w, structuredReply, tail+`data: {"choices":`)
		case 2:
			// Finish the stream successfully, but omit the required output so
			// runLLM requests a reply repair on the same shim.
			tail := strings.Replace(streamStopUsage, `"prompt_tokens":12`, `"prompt_tokens":160`, 1)
			writeCompletionStream(w, `{"outcome":"done"}`, tail+done)
		case 3:
			// If wrongly admitted, let the repair succeed so the ceiling
			// assertion detects the regression rather than a provider error.
			writeCompletionStream(w, structuredReply, streamStopUsage+done)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	var retries []int
	defer func(d func(int) time.Duration) { streamRetryDelay = d }(streamRetryDelay)
	streamRetryDelay = func(n int) time.Duration {
		retries = append(retries, n)
		return 0
	}
	r := runtimeRunner(t)
	r.b.Node, r.b.Outcomes = audit, []string{"done", flow.OutcomeLimit}
	r.b.Outputs = map[string]any{"verified": "boolean"}
	r.b.LLM = &protocol.LLMAccess{BaseURL: server.URL + "/v1", Models: []protocol.ModelInfo{{Name: "fake"}},
		Config: &flow.LLMConfig{
			Limits:  &flow.Limits{InputTokens: new(ceiling)},
			OnLimit: map[string]*flow.OnLimit{flow.LimitBudgetExceeded: {Action: flow.ActOutcome}},
		}}
	res := r.runLLM(ctx)
	gotRequests := requests.Load()
	if !slices.Equal(retries, []int{1}) || gotRequests < 2 {
		t.Fatalf("expected one stream retry and its provider request, got retries %v, %d requests, result %+v", retries, gotRequests, res)
	}
	if res.Error != "" || res.Outcome != flow.OutcomeLimit || res.Outputs["limit"] != flow.LimitBudgetExceeded ||
		res.Outputs["input_token_limit"] != ceiling || res.Outputs["step_id"] != audit || gotRequests != 2 {
		t.Fatalf("expected budget exhaustion at %d input tokens before a third dispatch; got %+v with %d provider requests", ceiling, res, gotRequests)
	}
}

func TestAuditRetryUsageAccounting(t *testing.T) {
	// runLLM owns the shim's counters. Bracket each exact charged total:
	// the next call must fit after all interrupted usage has been added.
	// Exact estimate for the small request's serialized fixture (including
	// model and stream options). Retries send the same request.
	const estimate = 125
	for _, tc := range []struct {
		cap, dispatches int
	}{
		{0, 4}, // No limit: all retries are dispatched.
		{estimate + 11, 1}, {estimate + 12, 2},
		{estimate + 28, 2}, {estimate + 29, 3},
		{estimate + 47, 3}, {estimate + 48, 4},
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
				if got := (req.ContentLength + 3) / 4; got != estimate {
					t.Errorf("fixture request estimate is %d, want %d", got, estimate)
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
					Limits:  &flow.Limits{},
					OnLimit: map[string]*flow.OnLimit{flow.LimitBudgetExceeded: {Action: flow.ActOutcome}},
				}}
			if tc.cap != 0 {
				r.b.LLM.Config.Limits.InputTokens = new(tc.cap)
			}
			res := r.runLLM(ctx)
			var want []string
			for i := 1; i <= tc.dispatches; i++ {
				if i > 1 {
					want = append(want, fmt.Sprintf("retry %d", i-1))
				}
				want = append(want, fmt.Sprintf("dispatch %d", i))
			}
			if tc.dispatches < len(inputs) {
				want = append(want, fmt.Sprintf("retry %d", tc.dispatches))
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
