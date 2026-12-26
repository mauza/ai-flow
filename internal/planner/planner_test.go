package planner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/llm"
	"github.com/mauza/ai-flow/internal/resolve"
)

func TestRenderRoundTrip(t *testing.T) {
	src, err := os.ReadFile("../resolve/testdata/good.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f, err := flow.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Render(f)
	if err != nil {
		t.Fatal(err)
	}
	back, err := flow.Parse([]byte(out))
	if err != nil {
		t.Fatalf("rendered YAML does not parse: %v\n%s", err, out)
	}
	a, _ := json.Marshal(f)
	b, _ := json.Marshal(back)
	if string(a) != string(b) {
		t.Errorf("round trip changed the flow\nbefore: %s\nafter:  %s\nyaml:\n%s", a, b, out)
	}
}

func TestRenderQuotesNamesYAMLReadsAsBooleans(t *testing.T) {
	src := `spec:
  start: "on"
  nodes:
    "on": {type: gate, prompt: Proceed, outcomes: ["yes", "no"], next: {"yes": "off", "no": $fail}}
    "off": {type: check, run: make, exit_codes: {"0": "y", "1": "n"}, next: {"y": $success, "n": "on"}}
`
	f, err := flow.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Render(f)
	if err != nil {
		t.Fatal(err)
	}
	back, err := flow.Parse([]byte(out))
	if err != nil {
		t.Fatalf("rendered YAML does not parse: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(f.Spec, back.Spec) {
		t.Errorf("round trip changed the flow:\n%s", out)
	}
}

func TestConvergeLastCandidateDiagnostics(t *testing.T) {
	invalid := "apiVersion: ai-flow/v1alpha1\nkind: Flow\nspec: {start: absent, nodes: {}}\n"
	valid := "apiVersion: ai-flow/v1alpha1\nkind: Flow\nspec:\n  start: ask\n  nodes:\n    ask:\n      type: gate\n      prompt: Proceed?\n      outcomes: [approve]\n      next: {approve: $success}\n"
	fence := func(body string) string { return "Latest explanation.\n```yaml\n" + body + "```" }
	for _, tc := range []struct {
		name    string
		replies []string
		body    string
		valid   bool
	}{
		{"missing", []string{"No flow provided."}, "", false},
		{"empty", []string{fence(" \n")}, "", false},
		{"parse", []string{fence("spec: [\n")}, "spec: [\n", false},
		{"invalid then missing", []string{fence(invalid), "No flow provided."}, "", false},
		{"invalid then parse", []string{fence(invalid), fence("spec: [\n")}, "spec: [\n", false},
		{"parse then invalid", []string{fence("spec: [\n"), fence(invalid)}, invalid, false},
		{"parse then valid", []string{fence("spec: [\n"), fence(valid)}, valid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load("../../deploy/config")
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls >= len(tc.replies) {
					t.Error("unexpected planner call")
					w.WriteHeader(400)
					return
				}
				reply := tc.replies[calls]
				calls++
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
			}))
			defer upstream.Close()
			cfg.Catalog.Planner.Model = "test"
			cfg.Catalog.Planner.Stream = false // This diagnostics mock returns JSON, not SSE.
			cfg.Catalog.Planner.MaxAttempts = len(tc.replies)
			cfg.Catalog.Models["test"] = &config.Model{Upstream: "test", Model: "test"}
			cfg.Env.LLM.Upstreams["test"] = config.Upstream{BaseURL: upstream.URL}
			p := New(cfg, llm.New(cfg), nil)
			req := Request{FlowName: "test", Project: "sandbox", Title: "Test"}
			res, err := p.Plan(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if res.Valid != tc.valid || res.Attempts != len(tc.replies) || calls != len(tc.replies) {
				t.Fatalf("unexpected result: %+v, calls=%d", res, calls)
			}
			rejected := len(tc.replies)
			if tc.valid {
				rejected--
			}
			if len(res.Repairs) != rejected || (rejected > 0 && !strings.HasPrefix(res.Repairs[0], "attempt 1: ")) {
				t.Fatalf("repairs %q, want %d", res.Repairs, rejected)
			}
			body := tc.body
			if body != "" {
				if normalized, err := p.normalize(body, req); err == nil {
					body = normalized
				}
			}
			if res.YAML != body {
				t.Fatalf("candidate mismatch: %q != %q", res.YAML, body)
			}
			if body != "" {
				want := p.validate(body, false)
				if !reflect.DeepEqual(res.Issues, want) {
					t.Fatalf("stale issues: got %+v, want %+v", res.Issues, want)
				}
			} else if len(res.Issues) != 1 || !strings.Contains(res.Issues[0].Message, "non-empty YAML") {
				t.Fatalf("missing extraction diagnostic: %+v", res.Issues)
			}
			if !res.Valid && !resolve.HasErrors(res.Issues) {
				t.Fatal("invalid result must explain its errors")
			}
			wantExplanation, _ := splitReply(tc.replies[len(tc.replies)-1])
			if res.Explanation != wantExplanation {
				t.Fatalf("stale explanation: %q", res.Explanation)
			}
		})
	}
}

func TestConvergeRejectsNoAttempts(t *testing.T) {
	cfg := &config.Config{}
	cfg.Catalog.Planner.Model = "test"
	for _, attempts := range []int{0, -1} {
		cfg.Catalog.Planner.MaxAttempts = attempts
		if _, err := New(cfg, nil, nil).converge(context.Background(), nil, Request{}); err == nil {
			t.Fatalf("accepted %d attempts", attempts)
		}
	}
}

func TestSplitReply(t *testing.T) {
	exp, body := splitReply("Here is the flow.\n\n```yaml\nkind: Flow\n```\nDone.")
	if body != "kind: Flow\n" || exp != "Here is the flow.\n\nDone." {
		t.Errorf("got %q / %q", exp, body)
	}
}

func TestPlannerRepairsDraftPullRequest(t *testing.T) {
	const draft = `spec:
  start: publish
  nodes:
    publish: {uses: preset/open-pull-request, with: {draft: true}, next: {done: $success}}
`
	const repaired = `with: {draft: false, body: "Not verified: optional browser QA was unavailable."}`
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	allowDrafts := false
	cfg.Projects["sandbox"].Spec.Review = &config.Review{Drafts: &allowDrafts}
	cfg.Projects["sandbox"].Spec.Planner.RequirePRMerge = false
	cfg.Catalog.Planner.Model = "test"
	cfg.Catalog.Planner.Stream = false
	cfg.Catalog.Planner.MaxAttempts = 2
	cfg.Catalog.Models["test"] = &config.Model{Upstream: "test", Model: "test"}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		last := request.Messages[len(request.Messages)-1].Content
		reply := draft
		if strings.Contains(last, "validation errors") {
			for _, want := range []string{"publish.with.draft", "review.drafts: false", "required checks pass", "Not verified", "$fail"} {
				if !strings.Contains(last, want) {
					t.Errorf("repair prompt missing %q: %s", want, last)
				}
			}
			reply = strings.Replace(draft, "with: {draft: true}", repaired, 1)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "```yaml\n" + reply + "```"}}}})
	}))
	defer upstream.Close()
	cfg.Env.LLM.Upstreams["test"] = config.Upstream{BaseURL: upstream.URL}
	res, err := New(cfg, llm.New(cfg), nil).Plan(t.Context(), Request{FlowName: "test", Project: "sandbox"})
	if err != nil || !res.Valid || res.Attempts != 2 || len(res.Repairs) != 1 || !strings.Contains(res.YAML, "Not verified") {
		t.Fatalf("expected repaired plan: %+v (%v)", res, err)
	}
}

func TestPlannerRepairsParkedPullRequest(t *testing.T) {
	const parked = `spec:
  start: pr
  nodes:
    pr: {type: action, action: open_pull_request, next: {done: ci}}
    ci: {type: action, action: wait_for_checks, next: {passed: $success, failed: $fail, none: $fail, timeout: $fail}}
`
	repaired := strings.Replace(parked, "passed: $success", "passed: ship", 1) +
		"    ship: {type: action, action: merge_pull_request, next: {merged: $success, conflict: $fail, blocked: $fail, timeout: $fail}}\n"
	for _, mode := range []string{"plan", "revise"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := config.Load("../../deploy/config")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Projects["sandbox"].Spec.Planner.RequirePRMerge = true
			cfg.Catalog.Planner.Model = "test"
			cfg.Catalog.Planner.Stream = false
			cfg.Catalog.Planner.MaxAttempts = 2
			cfg.Catalog.Models["test"] = &config.Model{Upstream: "test", Model: "test"}
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Messages []llm.Message }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				calls++
				reply := parked
				if calls == 2 {
					last := request.Messages[len(request.Messages)-1].Content
					if !strings.Contains(last, "ci.next.passed") || !strings.Contains(last, "successful merge") {
						t.Errorf("repair missing actionable route: %s", last)
					}
					reply = repaired
				}
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "```yaml\n" + reply + "```"}}}})
			}))
			defer upstream.Close()
			cfg.Env.LLM.Upstreams["test"] = config.Upstream{BaseURL: upstream.URL}
			p := New(cfg, llm.New(cfg), nil)
			req := Request{FlowName: "test", Project: "sandbox"}
			var res *Result
			if mode == "revise" {
				res, err = p.Revise(t.Context(), req, parked, nil, "Finish the release.")
			} else {
				res, err = p.Plan(t.Context(), req)
			}
			if err != nil || !res.Valid || res.Attempts != 2 || len(res.Repairs) != 1 {
				t.Fatalf("expected repaired plan: %+v (%v)", res, err)
			}
		})
	}
}
