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

func TestAgentAntigravityRejectsInputTokenCapBeforeStarting(t *testing.T) {
	r, reports, runs := agyLimitRunner(t, agyQuotaStderr, nil)
	r.b.LLM.Config.Limits = &flow.Limits{InputTokens: new(12)}
	res := r.runAgent(context.Background())
	if res.Error != `harness "antigravity" cannot enforce input_tokens` || res.Outcome != "" {
		t.Fatalf("expected an input_tokens configuration error, got %+v", res)
	}
	if runs() != 0 || len(*reports) != 0 {
		t.Fatalf("unsupported cap started the direct harness: %d runs, %d reports", runs(), len(*reports))
	}
}

func TestAgentAntigravityQuotaExhaustedIsALimit(t *testing.T) {
	r, reports, runs := agyLimitRunner(t, agyQuotaStderr, nil)
	res := r.runAgent(context.Background())
	if res.Outcome != "" || !strings.HasPrefix(res.Error, flow.LimitQuotaExhausted+": ") {
		t.Fatalf("want a terminal quota_exhausted limit error with no outcome, got %+v", res)
	}
	if res.Outputs["limit"] != flow.LimitQuotaExhausted {
		t.Fatalf("the typed cause must travel with the error: %+v", res.Outputs)
	}
	if len(*reports) != 1 {
		t.Fatalf("reports = %+v", *reports)
	}
	if lr := (*reports)[0]; lr.Kind != flow.LimitQuotaExhausted || lr.ResetAfterSeconds != 95*3600+41*60+42 {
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

// A saved flow may still say `then: retry` or `then: wait`; once the allowance
// is spent the step must end, not loop on the exhausted action.
func TestAgentAntigravityLimitPolicyCannotSpin(t *testing.T) {
	quota1s := "Individual quota reached. Resets in 1s."
	rate := `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","error_code":429}`
	cases := []struct {
		name, stderr, kind string
		ol                 *flow.OnLimit
		runs               int
	}{
		{"retry then retry", rate, flow.LimitRateLimited,
			&flow.OnLimit{Action: flow.ActRetry, Max: 1, Backoff: flow.Duration{Duration: time.Millisecond}, Then: flow.ActRetry}, 2},
		{"retry then wait", rate, flow.LimitRateLimited,
			&flow.OnLimit{Action: flow.ActRetry, Max: 1, Backoff: flow.Duration{Duration: time.Millisecond}, Then: flow.ActWait}, 2},
		{"wait then wait", quota1s, flow.LimitQuotaExhausted,
			&flow.OnLimit{Action: flow.ActWait, MaxWait: flow.Duration{Duration: time.Second}, Then: flow.ActWait}, 2},
		{"wait then retry", quota1s, flow.LimitQuotaExhausted,
			&flow.OnLimit{Action: flow.ActWait, MaxWait: flow.Duration{Duration: time.Second}, Then: flow.ActRetry}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _, runs := agyLimitRunner(t, c.stderr, map[string]*flow.OnLimit{c.kind: c.ol})
			done := make(chan *protocol.Result, 1)
			go func() { done <- r.runAgent(context.Background()) }()
			select {
			case res := <-done:
				if !strings.HasPrefix(res.Error, c.kind+": ") || runs() != c.runs {
					t.Fatalf("want terminal %s after %d runs, got %d runs: %+v", c.kind, c.runs, runs(), res)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("limit policy spun past its allowance")
			}
		})
	}
}

func TestAgentAntigravityUnrelatedFailureIsNotALimit(t *testing.T) {
	r, reports, _ := agyLimitRunner(t, "checked disk quota for 429 files; crashed", nil)
	res := r.runAgent(context.Background())
	if !strings.HasPrefix(res.Error, "agent finished without calling flow_finish") || len(*reports) != 0 {
		t.Fatalf("got %+v, reports %v", res, *reports)
	}
}

func TestAgentAntigravityQuotaFallsBackToPi(t *testing.T) {
	r, reports, runs := agyLimitRunner(t, agyQuotaStderr, map[string]*flow.OnLimit{
		flow.LimitQuotaExhausted: {Action: flow.ActFallback},
	})
	r.b.RunID, r.b.Seq, r.b.Node = "quota-run", 2, "agent"
	r.b.LLM.Config.Model = r.b.LLM.Models[0].Name
	r.b.LLM.Config.Fallbacks = []string{"fallback-model"}
	r.b.LLM.Models[0].UpstreamType = "antigravity"
	r.b.LLM.Models = append(r.b.LLM.Models, protocol.ModelInfo{Name: "fallback-model"})
	pi := filepath.Join(t.TempDir(), "fake-pi")
	if err := os.WriteFile(pi, []byte(`#!/bin/sh
while [ "$#" -gt 1 ] && [ "$1" != --model ]; do shift; done
printf '%s\n' "$2" >> "$AI_FLOW_RESULT.models"
[ "$1" = --model ] && [ "$2" = fallback-model ] || exit 4
printf '%s\n' '{"outcome":"done","summary":"fallback completed"}' > "$AI_FLOW_RESULT"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_FLOW_PI", pi)
	var transcript []byte
	broker := r.http.Transport
	r.http.Transport = runtimeTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/v1/transcript") && req.Header.Get(protocol.TranscriptFinalHeader) == "true" {
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			transcript = raw
			return runtimeResponse(), nil
		}
		return broker.RoundTrip(req)
	})
	res := r.run(context.Background())
	if runs() != 1 || len(*reports) != 1 || (*reports)[0].Kind != flow.LimitQuotaExhausted {
		t.Fatalf("want one direct harness invocation reporting quota_exhausted; agy starts: %d, reports: %+v, result: %+v", runs(), *reports, res)
	}
	models, err := os.ReadFile(filepath.Join(r.work, "flow", "result.json.models"))
	if os.IsNotExist(err) {
		t.Fatalf("fallback harness never started after quota_exhausted; outcome=%q error=%q", res.Outcome, res.Error)
	}
	if err != nil || string(models) != "fallback-model\n" {
		t.Fatalf("want one Pi invocation on fallback-model, got %q (read error: %v)", models, err)
	}
	if res.Error != "" || res.Outcome != "done" || res.Summary != "fallback completed" {
		t.Fatalf("want successful result from fallback harness, got %+v", res)
	}
	if !strings.Contains(string(transcript), `"type":"model_fallback"`) || !strings.Contains(string(transcript), "gemini-flash to fallback-model (pi)") {
		t.Fatalf("visit transcript did not record the switch: %q", transcript)
	}
	if want := protocol.FinalTranscriptKey(r.b.RunID, r.b.Seq, r.b.Node, transcript); res.TranscriptKey != want {
		t.Fatalf("visit result did not select the transcript recording the switch: got %q, want %q", res.TranscriptKey, want)
	}
}

func TestAgentAntigravityQuotaFallsBackOnSameHarness(t *testing.T) {
	r, reports, _ := agyLimitRunner(t, agyQuotaStderr, map[string]*flow.OnLimit{
		flow.LimitQuotaExhausted: {Action: flow.ActFallback},
	})
	r.b.Prompt = "original prompt"
	r.b.LLM.Models[0].UpstreamType = "antigravity"
	r.b.LLM.Config.Fallbacks = []string{"fallback-model"}
	r.b.LLM.Models = append(r.b.LLM.Models, protocol.ModelInfo{
		Name: "fallback-model", UpstreamModel: "fallback-slug", UpstreamType: "antigravity",
	})
	agy := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(agy, []byte(`#!/bin/sh
printf '%s\n' "$4" >> "$AI_FLOW_RESULT.models"
if [ "$4" = gemini-3.8-flash-medium ]; then
  printf '%s\n' 'Individual quota reached. Resets in 1h.' >&2
  exit 3
fi
[ "$4" = fallback-slug ] && [ "$2" = 'original prompt' ] || exit 4
case " $* " in *' --continue '*) exit 5;; esac
printf '%s\n' '{"outcome":"done","summary":"fallback completed"}' > "$AI_FLOW_RESULT"
`), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AI_FLOW_AGY", agy)
	res := r.runAgent(context.Background())
	models, err := os.ReadFile(filepath.Join(r.work, "flow", "result.json.models"))
	if res.Error != "" || res.Outcome != "done" || len(*reports) != 1 || err != nil || string(models) != "gemini-3.8-flash-medium\nfallback-slug\n" {
		t.Fatalf("want one direct invocation per model and a successful fallback; models %q (%v), reports %v, result %+v", models, err, *reports, res)
	}
}

func TestAgentAntigravityCanceledDuringQuotaReportDoesNotSwitch(t *testing.T) {
	r, _, runs := agyLimitRunner(t, agyQuotaStderr, map[string]*flow.OnLimit{
		flow.LimitQuotaExhausted: {Action: flow.ActFallback},
	})
	r.b.LLM.Models[0].UpstreamType = "antigravity"
	r.b.LLM.Config.Fallbacks = []string{"fallback-model"}
	r.b.LLM.Models = append(r.b.LLM.Models, protocol.ModelInfo{Name: "fallback-model"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker := r.http.Transport
	r.http.Transport = runtimeTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/limit" {
			cancel()
		}
		return broker.RoundTrip(req)
	})
	res := r.runAgent(ctx)
	_, err := os.Stat(filepath.Join(r.work, "flow", "pi"))
	if res.Error != "node timed out before calling flow_finish" || runs() != 1 || !os.IsNotExist(err) {
		t.Fatalf("want canceled visit without preparing a fallback; agy starts %d, Pi dir stat %v, result %+v", runs(), err, res)
	}
}
