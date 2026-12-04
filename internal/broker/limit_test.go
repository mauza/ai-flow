package broker

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

type limitCalls struct {
	quotaUp   string
	quotaIn   time.Duration
	quotaHits int
	rateUp    string
}

// limitBroker is a broker with a running antigravity agent visit whose pinned
// primary model is on the antigravity upstream and whose grant also covers a
// fallback model on another upstream.
func limitBroker(t *testing.T) (*Broker, string, *limitCalls) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "limit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{
		Env: config.Environment{LLM: config.LLM{Upstreams: map[string]config.Upstream{
			"antigravity": {Type: config.UpstreamAntigravity},
			"home":        {BaseURL: "http://litellm/v1"},
		}}},
		Catalog: config.Catalog{Models: map[string]*config.Model{
			"gemini-4-neon-high": {Upstream: "antigravity", Model: "gemini-4-neon-high"},
			"gpt-fallback":       {Upstream: "home", Model: "gpt-fallback"},
		}},
	}
	signer := grant.New([]byte("test-only-limit-signing-key"))
	b := New(cfg, st, nil, signer, &runtimeObjects{}, hub.New(), nil, nil)
	token := addLimitVisit(t, b, "lim")
	calls := &limitCalls{}
	b.SetVisitQuotaHook(func(up string, _ *store.Visit, _ time.Time, in time.Duration) {
		calls.quotaUp, calls.quotaIn, calls.quotaHits = up, in, calls.quotaHits+1
	})
	b.SetLimitHook(func(up string, _ time.Duration) { calls.rateUp = up })
	return b, token, calls
}

func addLimitVisit(t *testing.T, b *Broker, runID string) string {
	t.Helper()
	ctx := t.Context()
	if err := b.store.CreateRun(ctx, &store.Run{ID: runID, Status: store.RunRunning, CurrentNode: "work"}); err != nil {
		t.Fatal(err)
	}
	v, err := b.store.AddVisit(ctx, runID, "work", flow.TypeAgent)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.store.UpdateVisit(ctx, runID, v.Seq, map[string]any{"status": store.VisitRunning, "model": "gemini-4-neon-high"}); err != nil {
		t.Fatal(err)
	}
	token, err := b.signer.Mint(grant.Claims{Kind: "grant", Run: runID, Seq: v.Seq, Node: "work", Models: []string{"gemini-4-neon-high", "gpt-fallback"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func postLimit(b *Broker, token, body string) int {
	return runtimeRequest(b.Handler(), "POST", "/v1/limit", token, strings.NewReader(body)).Code
}

func TestBrokerLimitReportFiresHooks(t *testing.T) {
	b, token, calls := limitBroker(t)
	if code := postLimit(b, token, `{"kind":"quota_exhausted","reset_after_seconds":3600}`); code != 204 {
		t.Fatalf("status %d", code)
	}
	if calls.quotaUp != "antigravity" || calls.quotaIn != time.Hour || calls.rateUp != "" {
		t.Fatalf("hooks = %+v", calls)
	}
	if code := postLimit(b, token, `{"kind":"rate_limited"}`); code != 204 || calls.rateUp != "antigravity" {
		t.Fatalf("status %d, hooks = %+v", code, calls)
	}
	if code := postLimit(b, token, `{"kind":"context_exceeded"}`); code != 400 {
		t.Fatalf("other kinds are not upstream limits: status %d", code)
	}
}

// A pod can only speak for its own visit's primary upstream: a model it names
// (such as a granted fallback on another upstream) is ignored.
func TestBrokerLimitReportIgnoresCallerNamedModel(t *testing.T) {
	b, token, calls := limitBroker(t)
	if code := postLimit(b, token, `{"model":"gpt-fallback","kind":"quota_exhausted","reset_after_seconds":60}`); code != 204 {
		t.Fatalf("status %d", code)
	}
	if calls.quotaUp != "antigravity" {
		t.Fatalf("marked %q, want only the visit's own upstream", calls.quotaUp)
	}
}

func TestBrokerLimitReportNeedsAnActiveDirectUpstreamVisit(t *testing.T) {
	ctx := context.Background()
	t.Run("finished visit", func(t *testing.T) {
		b, token, calls := limitBroker(t)
		if err := b.store.UpdateVisit(ctx, "lim", 1, map[string]any{"status": store.VisitSucceeded}); err != nil {
			t.Fatal(err)
		}
		if code := postLimit(b, token, `{"kind":"quota_exhausted"}`); code != 403 || calls.quotaHits != 0 {
			t.Fatalf("status %d, hooks %+v", code, calls)
		}
	})
	t.Run("finished run", func(t *testing.T) {
		b, token, calls := limitBroker(t)
		if err := b.store.UpdateRun(ctx, "lim", map[string]any{"status": store.RunSucceeded}); err != nil {
			t.Fatal(err)
		}
		if code := postLimit(b, token, `{"kind":"quota_exhausted"}`); code != 403 || calls.quotaHits != 0 {
			t.Fatalf("status %d, hooks %+v", code, calls)
		}
	})
	t.Run("visit not on the antigravity upstream", func(t *testing.T) {
		b, token, calls := limitBroker(t)
		if err := b.store.UpdateVisit(ctx, "lim", 1, map[string]any{"model": "gpt-fallback"}); err != nil {
			t.Fatal(err)
		}
		if code := postLimit(b, token, `{"kind":"quota_exhausted"}`); code != 403 || calls.quotaHits != 0 {
			t.Fatalf("status %d, hooks %+v", code, calls)
		}
	})
	t.Run("not an agent visit", func(t *testing.T) {
		b, token, calls := limitBroker(t)
		if err := b.store.UpdateVisit(ctx, "lim", 1, map[string]any{"type": flow.TypeLLM}); err != nil {
			t.Fatal(err)
		}
		if code := postLimit(b, token, `{"kind":"quota_exhausted"}`); code != 403 || calls.quotaHits != 0 {
			t.Fatalf("status %d, hooks %+v", code, calls)
		}
	})
}

func TestBrokerLimitReportClampsTheReset(t *testing.T) {
	b, token, calls := limitBroker(t)
	for _, body := range []string{
		`{"kind":"quota_exhausted","reset_after_seconds":9223372036854775807}`,
		`{"kind":"quota_exhausted","reset_after_seconds":99999999999}`,
	} {
		if code := postLimit(b, token, body); code != 204 || calls.quotaIn != quota.MaxExhaustedFor {
			t.Fatalf("%s: status %d, reset %v, want clamp to %v", body, code, calls.quotaIn, quota.MaxExhaustedFor)
		}
	}
	if code := postLimit(b, token, `{"kind":"quota_exhausted","reset_after_seconds":-5}`); code != 204 || calls.quotaIn != 0 {
		t.Fatalf("negative reset: status %d, reset %v", code, calls.quotaIn)
	}
}

func TestBrokerSharedQuotaHoldCorroboration(t *testing.T) {
	const window = time.Hour
	for _, scenario := range []string{"single_report", "same_visit_repeat", "independent_visit", "late_report"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, first, _ := limitBroker(t)
				tracker := quota.New(b.cfg, b.store)
				if err := tracker.SetStateStore(t.Context(), b.store); err != nil {
					t.Fatal(err)
				}
				b.SetVisitQuotaHook(tracker.RecordVisitQuotaReport)
				post := func(token string) {
					t.Helper()
					w := runtimeRequest(b.Handler(), "POST", "/v1/limit", token, strings.NewReader(`{"kind":"quota_exhausted","reset_after_seconds":14400}`))
					if w.Code != 204 {
						t.Fatalf("POST /v1/limit: status %d, want 204; body: %s", w.Code, w.Body.String())
					}
				}
				holdUntil := func() time.Time {
					t.Helper()
					until, held := tracker.Unavailable("antigravity")
					if !held {
						t.Fatal("accepted quota report did not create a shared hold")
					}
					return until
				}
				checkCap := func(since time.Time, report string) {
					t.Helper()
					if got := holdUntil().Sub(since); got > window {
						t.Errorf("%s: shared hold is %s, want at most %s", report, got, window)
					}
				}

				start := time.Now()
				post(first)
				switch scenario {
				case "single_report":
					checkCap(start, "one accepted report")
				case "same_visit_repeat":
					time.Sleep(10 * time.Minute)
					post(first)
					// A newly exchanged grant does not make this a distinct visit.
					claims, err := b.signer.Verify(first, "grant")
					if err != nil {
						t.Fatal(err)
					}
					reminted, err := b.signer.Mint(*claims, time.Hour)
					if err != nil {
						t.Fatal(err)
					}
					post(reminted)
					checkCap(start, "repeat from the same visit")
					time.Sleep(50 * time.Minute)
					post(reminted)
					if until, held := tracker.Unavailable("antigravity"); held {
						t.Errorf("replay re-armed the hold until %s", until)
					}
				case "independent_visit":
					checkCap(start, "before independent corroboration")
					time.Sleep(10 * time.Minute)
					post(addLimitVisit(t, b, "independent"))
					if got := holdUntil().Sub(time.Now()); got <= window {
						t.Errorf("independent report within the window: shared hold remaining is %s, want more than %s", got, window)
					}
				case "late_report":
					holdUntil()
					time.Sleep(window + time.Second)
					if until, held := tracker.Unavailable("antigravity"); held {
						t.Errorf("shared hold did not expire after %s; remaining: %s", window, until.Sub(time.Now()))
					}
					late := time.Now()
					post(addLimitVisit(t, b, "late"))
					checkCap(late, "independent report after expiry")
				}
			})
		})
	}
}

// The llm-node path: a quota error from agy reports quota_exhausted with the
// parsed reset, not a generic rate limit.
func TestBrokerLLMAntigravityQuotaExhausted(t *testing.T) {
	b, c := llmTestBroker(t)
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy-quota")
	script := "#!/bin/sh\ncat <<'EOF'\n" +
		`{"status":"ERROR","error":"Individual quota reached. Resets in 4h.\nAGY_ERROR: {\"status\":\"RESOURCE_EXHAUSTED\",\"error_code\":429}"}` + "\nEOF\nexit 3\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_BROKER_AGY_TOKEN", `{"token":"dummy"}`)
	b.cfg.Env.LLM.Upstreams["antigravity"] = config.Upstream{Type: config.UpstreamAntigravity, AuthEnv: "TEST_BROKER_AGY_TOKEN", Binary: fakeAgy}
	b.cfg.Catalog.Models["gemini-4-neon-high"] = &config.Model{Upstream: "antigravity", Model: "gemini-4-neon-high", ContextTokens: 400000}
	c.Models = append(c.Models, "gemini-4-neon-high")
	tracker := quota.New(b.cfg, b.store)
	now := time.Now()
	tracker.RecordVisitQuotaReport("home", &store.Visit{RunID: "other", Seq: 1}, now, 6*time.Hour)
	var quotaUp string
	var quotaIn time.Duration
	b.SetQuotaHook(func(upstream string, resetIn time.Duration) {
		quotaUp, quotaIn = upstream, resetIn
		tracker.RecordQuotaExhausted(upstream, resetIn)
	})

	w := httptest.NewRecorder()
	b.llmChat(w, httptest.NewRequest("POST", "/llm/v1/chat/completions", strings.NewReader(`{"model":"gemini-4-neon-high","messages":[{"role":"user","content":"go"}]}`)), c)
	if w.Code != 429 || !strings.Contains(w.Body.String(), flow.LimitQuotaExhausted) || quotaUp != "antigravity" || quotaIn != 4*time.Hour {
		t.Fatalf("status %d body %s quota upstream %q reset %v", w.Code, w.Body.String(), quotaUp, quotaIn)
	}
	if until, held := tracker.Unavailable("antigravity"); !held || until.Before(now.Add(4*time.Hour)) {
		t.Fatalf("provider hold = %v (%t), want at least four hours from request start", until, held)
	}
	if until, held := tracker.Unavailable("home"); !held || !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("unrelated hold = %v (%t), want unchanged provisional hold", until, held)
	}
}

// An invalid model selection from agy must return 400 (non-retryable) rather
// than 502, so the step shim does not retry it as rate_limited.
func TestBrokerLLMAntigravityInvalidModelReturns400(t *testing.T) {
	b, c := llmTestBroker(t)
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy-bad-model")
	script := "#!/bin/sh\ncat <<'EOF'\n" +
		`{"status":"ERROR","error":"invalid model selection (--model \"gemini-3.8-flash-low\" --effort \"\"): model gemini-3.8-flash-low is not recognized as a known model"}` + "\nEOF\nexit 1\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_BROKER_AGY_TOKEN", `{"token":"dummy"}`)
	b.cfg.Env.LLM.Upstreams["antigravity"] = config.Upstream{Type: config.UpstreamAntigravity, AuthEnv: "TEST_BROKER_AGY_TOKEN", Binary: fakeAgy}
	b.cfg.Catalog.Models["gemini-3.8-flash-low"] = &config.Model{Upstream: "antigravity", Model: "gemini-3.8-flash-low", ContextTokens: 200000}
	c.Models = append(c.Models, "gemini-3.8-flash-low")
	var rateUp string
	b.SetLimitHook(func(up string, _ time.Duration) { rateUp = up })

	w := httptest.NewRecorder()
	b.llmChat(w, httptest.NewRequest("POST", "/llm/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.8-flash-low","messages":[{"role":"user","content":"go"}]}`)), c)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "invalid model selection") || rateUp != "" {
		t.Fatalf("status %d body %s rateUp %q, want 400 with no rate limit", w.Code, w.Body.String(), rateUp)
	}
}
