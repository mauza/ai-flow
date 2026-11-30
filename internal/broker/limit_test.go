package broker

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

// A direct-upstream harness reports its quota/rate limit; the broker maps the
// model to its upstream and fires the matching hook.
func TestBrokerLimitReportFiresHooks(t *testing.T) {
	b, c := llmTestBroker(t)
	b.cfg.Catalog.Models["gemini-4-neon-high"] = &config.Model{Upstream: "antigravity", Model: "gemini-4-neon-high"}
	c.Models = append(c.Models, "gemini-4-neon-high")
	var quotaUp, rateUp string
	var quotaIn time.Duration
	b.SetQuotaHook(func(up string, resetIn time.Duration) { quotaUp, quotaIn = up, resetIn })
	b.SetLimitHook(func(up string, _ time.Duration) { rateUp = up })

	post := func(body string) int {
		w := httptest.NewRecorder()
		b.limit(w, httptest.NewRequest("POST", "/v1/limit", strings.NewReader(body)), c)
		return w.Code
	}
	if code := post(`{"model":"gemini-4-neon-high","kind":"quota_exhausted","reset_after_seconds":3600}`); code != 204 {
		t.Fatalf("status %d", code)
	}
	if quotaUp != "antigravity" || quotaIn != time.Hour || rateUp != "" {
		t.Fatalf("quota hook = %q %v, rate hook = %q", quotaUp, quotaIn, rateUp)
	}
	if code := post(`{"model":"gemini-4-neon-high","kind":"rate_limited"}`); code != 204 || rateUp != "antigravity" {
		t.Fatalf("status %d, rate hook = %q", code, rateUp)
	}
	if code := post(`{"model":"not-granted","kind":"quota_exhausted"}`); code != 403 {
		t.Fatalf("ungranted model: status %d", code)
	}
	if code := post(`{"model":"gemini-4-neon-high","kind":"context_exceeded"}`); code != 400 {
		t.Fatalf("other kinds are not upstream limits: status %d", code)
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
