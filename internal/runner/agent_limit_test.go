package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

const agyQuotaStderr = `error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 95h41m42s.
AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached...","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true}`

// agyLimitRunner runs an antigravity agent step whose fake agy writes stderr
// and exits 3, as the real CLI did when the subscription quota ran out. It
// returns the runner, the limit reports the control plane received and how
// many times agy was started.
func agyLimitRunner(t *testing.T, stderr string, onLimit map[string]*flow.OnLimit) (*Runner, *[]protocol.LimitReport, func() int) {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	agy := filepath.Join(dir, "fake-agy")
	writeFile(t, agy, "#!/bin/sh\necho x >> "+count+"\ncat >&2 <<'EOF'\n"+stderr+"\nEOF\nexit 3\n")
	os.Chmod(agy, 0o700)
	t.Setenv("AI_FLOW_AGY", agy)
	t.Setenv("ANTIGRAVITY_OAUTH_TOKEN", `{"token":"dummy"}`)

	r := runtimeRunner(t)
	var mu sync.Mutex
	var reports []protocol.LimitReport
	r.http = &http.Client{Transport: runtimeTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/limit" {
			var lr protocol.LimitReport
			b, _ := io.ReadAll(req.Body)
			json.Unmarshal(b, &lr)
			mu.Lock()
			reports = append(reports, lr)
			mu.Unlock()
		}
		resp := runtimeResponse()
		resp.Body = io.NopCloser(strings.NewReader(`{}`))
		return resp, nil
	})}
	r.b.Type = flow.TypeAgent
	r.b.Harness = "antigravity"
	r.b.Outcomes = []string{"done"}
	r.b.LLM = &protocol.LLMAccess{Models: []protocol.ModelInfo{{Name: "gemini-flash", UpstreamModel: "gemini-3.8-flash-medium"}},
		Config: &flow.LLMConfig{OnLimit: onLimit}}
	return r, &reports, func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "x")
	}
}

func TestAgentAntigravityQuotaExhaustedIsALimit(t *testing.T) {
	r, reports, runs := agyLimitRunner(t, agyQuotaStderr, nil)
	res := r.runAgent(context.Background())
	if !strings.HasPrefix(res.Error, flow.LimitQuotaExhausted+": ") {
		t.Fatalf("want a quota_exhausted limit error, got %+v", res)
	}
	if len(*reports) != 1 {
		t.Fatalf("reports = %+v", *reports)
	}
	if lr := (*reports)[0]; lr.Kind != flow.LimitQuotaExhausted || lr.Model != "gemini-flash" || lr.ResetAfterSeconds != 95*3600+41*60+42 {
		t.Fatalf("report = %+v", lr)
	}
	if runs() != 1 {
		t.Fatalf("a spent quota must not be retried: agy ran %d times", runs())
	}
}

func TestAgentAntigravityQuotaHonorsOutcomePolicy(t *testing.T) {
	r, _, _ := agyLimitRunner(t, agyQuotaStderr, map[string]*flow.OnLimit{flow.LimitQuotaExhausted: {Action: flow.ActOutcome}})
	res := r.runAgent(context.Background())
	if res.Error != "" || res.Outcome != flow.OutcomeLimit || res.Outputs["limit"] != flow.LimitQuotaExhausted {
		t.Fatalf("want limit outcome, got %+v", res)
	}
}

func TestAgentAntigravityRateLimitRetriesThenFails(t *testing.T) {
	stderr := `AGY_ERROR: {"short_error":"slow down","status":"RESOURCE_EXHAUSTED","error_code":429}`
	r, reports, runs := agyLimitRunner(t, stderr, map[string]*flow.OnLimit{flow.LimitRateLimited: {Action: flow.ActRetry, Max: 2, Backoff: flow.Duration{Duration: time.Millisecond}, Then: flow.ActFail}})
	res := r.runAgent(context.Background())
	if !strings.HasPrefix(res.Error, flow.LimitRateLimited+": ") {
		t.Fatalf("want rate_limited, got %+v", res)
	}
	if runs() != 3 || len(*reports) != 3 {
		t.Fatalf("want 1 run + 2 retries, got %d runs, %d reports", runs(), len(*reports))
	}
}

func TestAgentAntigravityUnrelatedFailureIsNotALimit(t *testing.T) {
	r, reports, _ := agyLimitRunner(t, "checked disk quota for 429 files; crashed", nil)
	res := r.runAgent(context.Background())
	if !strings.HasPrefix(res.Error, "agent finished without calling flow_finish") || len(*reports) != 0 {
		t.Fatalf("got %+v, reports %v", res, *reports)
	}
}
