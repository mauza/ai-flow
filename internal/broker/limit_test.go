package broker

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	ctx := context.Background()
	if err := st.CreateRun(ctx, &store.Run{ID: "lim", Status: store.RunRunning, CurrentNode: "work"}); err != nil {
		t.Fatal(err)
	}
	v, err := st.AddVisit(ctx, "lim", "work", flow.TypeAgent)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateVisit(ctx, "lim", v.Seq, map[string]any{"status": store.VisitRunning, "model": "gemini-4-neon-high"}); err != nil {
		t.Fatal(err)
	}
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
	token, err := signer.Mint(grant.Claims{Kind: "grant", Run: "lim", Seq: v.Seq, Node: "work", Models: []string{"gemini-4-neon-high", "gpt-fallback"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	b := New(cfg, st, nil, signer, &runtimeObjects{}, hub.New(), nil, nil)
	calls := &limitCalls{}
	b.SetQuotaHook(func(up string, in time.Duration) {
		calls.quotaUp, calls.quotaIn, calls.quotaHits = up, in, calls.quotaHits+1
	})
	b.SetLimitHook(func(up string, _ time.Duration) { calls.rateUp = up })
	return b, token, calls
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
	var quotaIn time.Duration
	b.SetQuotaHook(func(_ string, resetIn time.Duration) { quotaIn = resetIn })

	w := httptest.NewRecorder()
	b.llmChat(w, httptest.NewRequest("POST", "/llm/v1/chat/completions", strings.NewReader(`{"model":"gemini-4-neon-high","messages":[{"role":"user","content":"go"}]}`)), c)
	if w.Code != 429 || !strings.Contains(w.Body.String(), flow.LimitQuotaExhausted) || quotaIn != 4*time.Hour {
		t.Fatalf("status %d body %s quotaIn %v", w.Code, w.Body.String(), quotaIn)
	}
}
