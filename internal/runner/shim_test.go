package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

// upstream answers each call with the next scripted response and records the model asked for.
type upstream struct {
	mu     sync.Mutex
	script []func(w http.ResponseWriter)
	models []string
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	u.mu.Lock()
	u.models = append(u.models, body["model"].(string))
	var f func(http.ResponseWriter)
	if len(u.script) > 0 {
		f, u.script = u.script[0], u.script[1:]
	}
	u.mu.Unlock()
	if f == nil {
		f = ok(10)
	}
	f(w)
}

func ok(tokens int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "hi"}}},
			"usage":   map[string]any{"prompt_tokens": tokens, "completion_tokens": tokens},
		})
	}
}

func fail(status int, typ, msg string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": typ, "message": msg}})
	}
}

func newTestShim(t *testing.T, u *upstream, cfg *flow.LLMConfig, models ...string) (*Shim, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(u)
	t.Cleanup(srv.Close)
	var infos []protocol.ModelInfo
	for _, m := range models {
		infos = append(infos, protocol.ModelInfo{Name: m})
	}
	s := NewShim(&protocol.LLMAccess{BaseURL: srv.URL, Models: infos, Config: cfg}, "grant")
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	return s, &slept
}

func jsonBody(v any) *bytes.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}

func call(s *Shim) error {
	_, err := s.Complete(context.Background(), map[string]any{"messages": []any{}})
	return err
}

func TestShimRetryThenSucceed(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(429, "", "slow down"), fail(503, "", "busy")}}
	s, slept := newTestShim(t, u, &flow.LLMConfig{OnLimit: map[string]*flow.OnLimit{
		flow.LimitRateLimited: {Action: flow.ActRetry, Max: 3, Backoff: flow.Duration{Duration: time.Second}},
	}}, "a")
	if err := call(s); err != nil {
		t.Fatal(err)
	}
	if len(*slept) != 2 || (*slept)[0] != time.Second {
		t.Errorf("slept %v (Retry-After 1s expected first)", *slept)
	}
	if st := s.StopInfo(); st != nil {
		t.Errorf("unexpected stop %+v", st)
	}
}

func TestShimRetryThenFallback(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(429, "", "x"), fail(429, "", "x"), fail(429, "", "x")}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{OnLimit: map[string]*flow.OnLimit{
		flow.LimitRateLimited: {Action: flow.ActRetry, Max: 2, Then: flow.ActFallback},
	}}, "big", "small")
	if err := call(s); err != nil {
		t.Fatal(err)
	}
	want := []string{"big", "big", "big", "small"}
	if len(u.models) != len(want) {
		t.Fatalf("models %v", u.models)
	}
	for i := range want {
		if u.models[i] != want[i] {
			t.Fatalf("models %v, want %v", u.models, want)
		}
	}
	if s.CurrentModel() != "small" {
		t.Errorf("current %s", s.CurrentModel())
	}
}

func TestShimQuotaWaitsThenFails(t *testing.T) {
	quota := fail(429, "insufficient_quota", "You exceeded your current quota")
	u := &upstream{script: []func(http.ResponseWriter){quota, quota, quota}}
	s, slept := newTestShim(t, u, &flow.LLMConfig{OnLimit: map[string]*flow.OnLimit{
		flow.LimitQuotaExhausted: {Action: flow.ActWait, MaxWait: flow.Duration{Duration: 2 * time.Second}, Then: flow.ActFail},
	}}, "a")
	if err := call(s); err == nil {
		t.Fatal("want failure after max_wait")
	}
	if len(*slept) != 2 {
		t.Errorf("slept %v, want two 1s waits within the 2s max_wait", *slept)
	}
	st := s.StopInfo()
	if st == nil || st.Kind != flow.LimitQuotaExhausted || st.Action != flow.ActFail {
		t.Errorf("stop %+v", st)
	}
	select {
	case <-s.Done():
	default:
		t.Error("Done not closed")
	}
}

func TestShimBudgetOutcome(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(429, flow.LimitBudgetExceeded, "node budget of $0.10 is used up")}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{OnLimit: map[string]*flow.OnLimit{
		flow.LimitBudgetExceeded: {Action: flow.ActOutcome},
	}}, "a")
	call(s)
	st := s.StopInfo()
	if st == nil || st.Kind != flow.LimitBudgetExceeded || st.Action != flow.ActOutcome {
		t.Fatalf("stop %+v", st)
	}
	// once stopped, further calls are refused without reaching upstream
	before := len(u.models)
	call(s)
	if len(u.models) != before {
		t.Error("stopped shim still called upstream")
	}
}

func TestShimContextExceededFails(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(400, "", "This model's maximum context length is 8192 tokens")}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{OnLimit: map[string]*flow.OnLimit{flow.LimitContextExceeded: {Action: flow.ActFail}}}, "a")
	call(s)
	if st := s.StopInfo(); st == nil || st.Kind != flow.LimitContextExceeded {
		t.Fatalf("stop %+v", st)
	}
}

func TestShimOwnTokenLimit(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){ok(400), ok(400)}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{Tokens: 1000}, OnLimit: map[string]*flow.OnLimit{
		flow.LimitBudgetExceeded: {Action: flow.ActOutcome},
	}}, "a")
	srv := httptest.NewServer(s.handle("/chat/completions")) // exercise the harness-facing path
	defer srv.Close()
	for i := 0; i < 2; i++ {
		resp, err := http.Post(srv.URL, "application/json", jsonBody(map[string]any{"messages": []any{}}))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	st := s.StopInfo()
	if st == nil || st.Kind != flow.LimitBudgetExceeded || st.Action != flow.ActOutcome {
		t.Fatalf("after 1600 tokens with a 1000 limit: stop %+v", st)
	}
}

func TestShimNonLimitErrorPassesThrough(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(400, "invalid_request_error", "bad tool schema")}}
	s, _ := newTestShim(t, u, nil, "a")
	if err := call(s); err == nil {
		t.Fatal("want error")
	}
	if s.StopInfo() != nil {
		t.Error("a plain 400 must not stop the node")
	}
}

// A step stopped by its turn limit gets a few calls of grace to report, as a
// token-budget stop does (its call counter is already past the limit).
func TestShimGraceAfterTurnLimit(t *testing.T) {
	u := &upstream{}
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{Turns: 2}}, "a")
	call(s)
	call(s)
	if err := call(s); err == nil || s.StopInfo() == nil {
		t.Fatalf("third call should hit the turn limit: %v", err)
	}
	if !s.Grace(1000) {
		t.Fatal("grace refused")
	}
	if err := call(s); err != nil {
		t.Fatalf("grace call: %v", err)
	}
}

func TestShimCacheAwareTokenLimit(t *testing.T) {
	cachedCall := func(in, cached, out int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "hi"}}},
				"usage": map[string]any{
					"prompt_tokens":         in,
					"completion_tokens":     out,
					"prompt_tokens_details": map[string]any{"cached_tokens": cached},
				},
			})
		}
	}
	// Each call has 1000 input tokens, 900 cached, 50 output => 150 effective tokens.
	// 3 calls = 450 effective (< 500 cap) even though total = 3150.
	// 4th call = 600 effective (> 500 cap) => triggers budget_exceeded.
	u := &upstream{script: []func(http.ResponseWriter){
		cachedCall(1000, 900, 50),
		cachedCall(1000, 900, 50),
		cachedCall(1000, 900, 50),
		cachedCall(1000, 900, 50),
	}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{Tokens: 500}, OnLimit: map[string]*flow.OnLimit{
		flow.LimitBudgetExceeded: {Action: flow.ActOutcome},
	}}, "a")
	for i := 0; i < 3; i++ {
		if err := call(s); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if st := s.StopInfo(); st != nil {
			t.Fatalf("call %d stopped prematurely despite cached tokens: %+v", i, st)
		}
	}
	call(s)
	st := s.StopInfo()
	if st == nil || st.Kind != flow.LimitBudgetExceeded || st.Action != flow.ActOutcome {
		t.Fatalf("4th call should trip effective token cap: %+v", st)
	}
}

func TestShimModelCallCapCountsLimitAttempts(t *testing.T) {
	for _, action := range []string{flow.ActRetry, flow.ActWait, flow.ActFallback} {
		t.Run(action, func(t *testing.T) {
			rejected := fail(429, "", "slow down")
			u := &upstream{script: []func(http.ResponseWriter){rejected, rejected}}
			s, slept := newTestShim(t, u, &flow.LLMConfig{
				Limits: &flow.Limits{ModelCalls: new(2)},
				OnLimit: map[string]*flow.OnLimit{
					flow.LimitRateLimited:    {Action: action},
					flow.LimitBudgetExceeded: {Action: flow.ActOutcome},
				},
			}, "first", "second", "third")
			if err := call(s); err == nil {
				t.Fatal("expected budget exhaustion")
			}
			st := s.StopInfo()
			if st == nil || st.Kind != flow.LimitBudgetExceeded || st.result("test").Outcome != flow.OutcomeLimit || s.Grace(1000) {
				t.Fatalf("expected hard, routable budget exhaustion, got %+v", st)
			}
			if len(u.models) != 2 || (action == flow.ActFallback && u.models[1] != "second") {
				t.Fatalf("dispatched to %v", u.models)
			}
			if action != flow.ActFallback && len(*slept) != 1 {
				t.Fatalf("must not wait for a request that cannot be dispatched: %v", *slept)
			}
		})
	}
}

func TestShimModelCallCapInterruptsBackoff(t *testing.T) {
	for _, action := range []string{flow.ActRetry, flow.ActWait} {
		t.Run(action, func(t *testing.T) {
			u := &upstream{script: []func(http.ResponseWriter){fail(429, "", "slow down")}}
			s, _ := newTestShim(t, u, &flow.LLMConfig{
				Limits: &flow.Limits{ModelCalls: new(2)},
				OnLimit: map[string]*flow.OnLimit{
					flow.LimitRateLimited: {Action: action},
				},
			}, "a")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			waiting := make(chan struct{})
			s.sleep = func(ctx context.Context, _ time.Duration) error {
				close(waiting)
				<-ctx.Done()
				return ctx.Err()
			}
			result := make(chan error, 1)
			go func() {
				_, err := s.Complete(ctx, map[string]any{"messages": []any{}})
				result <- err
			}()
			select {
			case <-waiting:
			case <-ctx.Done():
				t.Fatal("first request did not enter backoff")
			}
			if err := call(s); err != nil {
				t.Fatalf("concurrent request could not use the final slot: %v", err)
			}
			err := <-result
			if ctx.Err() != nil || err == nil || err.Error() != "llm budget_exceeded: model-call limit 2 reached" || len(u.models) != 2 {
				t.Fatalf("want immediate model-call exhaustion with two dispatches, got %v (context: %v, dispatches: %v)", err, ctx.Err(), u.models)
			}
		})
	}
}

func TestAuditInputBudgetRejectsOversizedDispatch(t *testing.T) {
	const (
		audit   = "sweep_audit"
		ceiling = 4096
		charged = 4064
	)
	// Both scripted replies succeed so a provider error cannot mask admission.
	u := &upstream{script: []func(http.ResponseWriter){ok(charged), ok(64)}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{
		Limits:  &flow.Limits{InputTokens: new(ceiling)},
		OnLimit: map[string]*flow.OnLimit{flow.LimitBudgetExceeded: {Action: flow.ActOutcome}},
	}, "fake")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	complete := func(prompt string) error {
		_, err := s.Complete(ctx, map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": prompt},
		}})
		return err
	}
	if err := complete("Audit this."); err != nil {
		t.Fatalf("initial request failed: %v", err)
	}
	if in, _, calls := s.Usage(); in != charged || calls != 1 {
		t.Fatalf("expected one completion charging %d input tokens, got %d calls and %d tokens", charged, calls, in)
	}

	// This prompt should fit the full cap but is far larger than the 32 tokens left.
	err := complete(strings.Repeat("Please review this audit evidence. ", 64))
	u.mu.Lock()
	dispatches := len(u.models)
	u.mu.Unlock()
	if dispatches != 1 {
		t.Errorf("oversized request reached the scripted provider with %d input tokens remaining: got %d total dispatches, want 1 (completion error: %v)", ceiling-charged, dispatches, err)
	}
	st := s.StopInfo()
	if st == nil || err == nil {
		t.Fatalf("expected typed budget stop, got stop %+v and completion error %v", st, err)
	}
	if res := st.result(audit); res.Error != "" || res.Outcome != flow.OutcomeLimit ||
		res.Outputs["limit"] != flow.LimitBudgetExceeded || res.Outputs["input_token_limit"] != ceiling || res.Outputs["step_id"] != audit {
		t.Errorf("expected typed budget-exceeded outcome for %s at cap %d, got %+v", audit, ceiling, res)
	}
}

func TestShimInputTokenCapConcurrentAdmission(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	u := &upstream{script: []func(http.ResponseWriter){func(w http.ResponseWriter) {
		close(entered)
		<-release
		ok(7)(w)
	}}}
	// One estimated request fits, but not two. The provider has not reported
	// any usage when the overlapping request is rejected.
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{InputTokens: new(12)}}, "fake")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	complete := func() error {
		_, err := s.Complete(ctx, map[string]any{"messages": []any{}})
		return err
	}
	result := make(chan error, 1)
	go func() { result <- complete() }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first request did not reach the provider")
	}
	if in, _, _ := s.Usage(); in != 0 {
		t.Errorf("reservation appeared as observed input: %d", in)
	}
	if err := complete(); err == nil || s.StopInfo() == nil || s.StopInfo().inputTokenLimit != 12 {
		t.Errorf("overlapping request should hit the input budget, got %v (stop %+v)", err, s.StopInfo())
	}
	finish()
	if err := <-result; err != nil {
		t.Errorf("admitted request should finish: %v", err)
	}
	if in, out, _ := s.Usage(); in != 7 || out != 7 || s.reservedIn != 0 || len(u.models) != 1 {
		t.Errorf("want one dispatch with 7 input and 7 output tokens and no reservation; got %d dispatches, usage %d/%d, reserved %d", len(u.models), in, out, s.reservedIn)
	}
}

func TestShimInputTokenCapReleasesFailedAttempt(t *testing.T) {
	u := &upstream{script: []func(http.ResponseWriter){fail(429, "", "slow down"), ok(5)}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{
		Limits:  &flow.Limits{InputTokens: new(12)},
		OnLimit: map[string]*flow.OnLimit{flow.LimitRateLimited: {Action: flow.ActRetry}},
	}, "fake")
	if err := call(s); err != nil {
		t.Fatalf("retry should fit after releasing the first attempt's reservation: %v", err)
	}
	if in, out, _ := s.Usage(); in != 5 || out != 5 || s.reservedIn != 0 || len(u.models) != 2 {
		t.Errorf("want two dispatches with 5 input and 5 output tokens and no reservation; got %d dispatches, usage %d/%d, reserved %d", len(u.models), in, out, s.reservedIn)
	}
}

func TestShimInputTokenCapBlocksRedispatch(t *testing.T) {
	const cap = 32
	for _, action := range []string{flow.ActRetry, flow.ActWait, flow.ActFallback} {
		t.Run(action, func(t *testing.T) {
			pending := make(chan struct{})
			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			defer releaseOnce()
			u := &upstream{script: []func(http.ResponseWriter){func(w http.ResponseWriter) {
				if action == flow.ActFallback {
					close(pending)
					<-release
				}
				fail(429, "", "slow down")(w)
			}, ok(cap)}}
			s, _ := newTestShim(t, u, &flow.LLMConfig{
				Limits: &flow.Limits{InputTokens: new(cap)},
				OnLimit: map[string]*flow.OnLimit{
					flow.LimitRateLimited:    {Action: action},
					flow.LimitBudgetExceeded: {Action: flow.ActOutcome},
				},
			}, "first", "second")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			s.sleep = func(ctx context.Context, _ time.Duration) error {
				close(pending)
				<-ctx.Done()
				return ctx.Err()
			}
			result := make(chan error, 1)
			go func() {
				_, err := s.Complete(ctx, map[string]any{"messages": []any{}})
				result <- err
			}()
			select {
			case <-pending:
			case <-ctx.Done():
				t.Fatal("first request did not reach the provider or backoff")
			}
			if err := call(s); err != nil {
				t.Fatalf("call using the remaining budget failed: %v", err)
			}
			releaseOnce()
			err := <-result
			if ctx.Err() != nil || err == nil || err.Error() != "llm budget_exceeded: input-token limit 32 reached" || len(u.models) != 2 {
				t.Errorf("want input-token exhaustion with two dispatches, got %v (context: %v, dispatches: %v)", err, ctx.Err(), u.models)
			}
			st := s.StopInfo()
			if st == nil || st.result("test").Outcome != flow.OutcomeLimit || s.Grace(1000) {
				t.Fatalf("expected hard, routable input-token exhaustion, got %+v", st)
			}
		})
	}
}

func TestShimModelCallCapSurvivesTokenGrace(t *testing.T) {
	u := &upstream{}
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{Tokens: 10, ModelCalls: new(2)}}, "a")
	if err := call(s); err != nil || !s.Grace(1000) {
		t.Fatalf("expected token grace with one slot left: call error %v, stop %+v", err, s.StopInfo())
	}
	if err := call(s); err != nil {
		t.Fatalf("the last slot should be usable during grace: %v", err)
	}
	if err := call(s); err == nil || s.StopInfo() == nil || !s.StopInfo().hard() || len(u.models) != 2 {
		t.Fatalf("grace must not reset or raise the model-call cap: call error %v, stop %+v, dispatched %v", err, s.StopInfo(), u.models)
	}
}

func TestShimModelCallCapConcurrentAdmission(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	u := &upstream{script: []func(http.ResponseWriter){func(w http.ResponseWriter) {
		close(entered)
		<-release
		ok(10)(w)
	}}}
	s, _ := newTestShim(t, u, &flow.LLMConfig{Limits: &flow.Limits{ModelCalls: new(1)}}, "a")
	first := make(chan error, 1)
	go func() { first <- call(s) }()
	<-entered
	// The first request is still running. Its slot must already be spent.
	if err := call(s); err == nil || s.StopInfo() == nil || s.StopInfo().Kind != flow.LimitBudgetExceeded {
		t.Errorf("second request should exhaust the cap: %v", err)
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("first request did not complete: %v", err)
	}
	if len(u.models) != 1 {
		t.Fatalf("dispatched %d times, want one", len(u.models))
	}
}
