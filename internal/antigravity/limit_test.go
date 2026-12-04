package antigravity

import (
	"testing"
	"time"
)

const quotaMsg = "error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 95h41m42s.\n" +
	`AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached...","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true}`

func TestParseLimit(t *testing.T) {
	cases := []struct {
		name, text string
		quota, rl  bool
		reset      time.Duration
	}{
		{"real quota message", quotaMsg, true, false, 95*time.Hour + 41*time.Minute + 42*time.Second},
		{"quota without reset", "Individual quota reached.", true, false, 0},
		{"reset days", "quota exceeded. Resets in 2d", true, false, 48 * time.Hour},
		{"reset hours", "Quota reached, resets in 4h", true, false, 4 * time.Hour},
		{"reset minutes", "quota reached. Reset in 30 minutes.", true, false, 30 * time.Minute},
		{"structured 429 without quota text", `AGY_ERROR: {"short_error":"slow down","status":"RESOURCE_EXHAUSTED","error_code":429}`, false, true, 0},
		{"rate limit text", "RESOURCE_EXHAUSTED: rate limit exceeded (429)", false, true, 0},
		{"bare quota in a log line", "checked disk quota for the repo: fine", false, false, 0},
		{"bare 429 in a log line", "fetched 429 files", false, false, 0},
		{"unrelated AGY_ERROR", `AGY_ERROR: {"short_error":"boom","status":"INTERNAL","error_code":500}`, false, false, 0},
	}
	for _, c := range cases {
		got := ParseLimit(c.text)
		if got.Quota != c.quota || got.RateLimit != c.rl || got.ResetIn != c.reset {
			t.Errorf("%s: got %+v, want quota=%v rate=%v reset=%v", c.name, got, c.quota, c.rl, c.reset)
		}
	}
}

func TestClassifyErrorQuotaBeatsRateLimit(t *testing.T) {
	e := classifyError("ERROR", quotaMsg)
	if !e.QuotaLimit || e.RateLimit || e.ResetIn != 95*time.Hour+41*time.Minute+42*time.Second {
		t.Fatalf("got %+v", e)
	}
}

func TestClassifyErrorInvalidModelIsBadRequest(t *testing.T) {
	e := classifyError("ERROR", `invalid model selection (--model "gemini-3.8-flash-low" --effort ""): model gemini-3.8-flash-low is not recognized as a known model or custom model in settings`)
	if !e.BadRequest || e.RateLimit || e.QuotaLimit || e.AuthError {
		t.Fatalf("got %+v, want BadRequest only", e)
	}
}
