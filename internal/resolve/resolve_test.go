package resolve

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

func loadCfg(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func loadFlow(t *testing.T, path string) *flow.Flow {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := flow.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestGoodFlowValidates(t *testing.T) {
	cfg := loadCfg(t)
	r := Resolve(loadFlow(t, "testdata/good.yaml"), cfg)
	for _, i := range Validate(r, cfg) {
		t.Errorf("unexpected issue: %s", i)
	}
	fix := r.Nodes["fix"]
	if fix.Type != flow.TypeAgent || fix.Harness != "pi" || fix.Runtime != "agent-base" {
		t.Errorf("preset/defaults not applied: %+v", fix.Node)
	}
	if fix.Model != cfg.Catalog.Planner.Model || len(fix.LLM.Fallbacks) != 0 {
		t.Errorf("current catalog model should have no fallbacks: %+v", fix.LLM)
	}
	if got := fix.LLM.OnLimit["rate_limited"]; got == nil || got.Action != flow.ActRetry || got.Max != 5 || got.Then != flow.ActFail {
		t.Errorf("built-in rate limit policy not inherited: %+v", got)
	}
	if fix.LLM.Limits == nil || fix.LLM.Limits.Tokens != 400000 {
		t.Errorf("node limits should win over catalog defaults: %+v", fix.LLM.Limits)
	}
	if l := r.Nodes["reproduce"].LLM.Limits; l == nil || l.Tokens != 500000 || l.Turns != 80 {
		t.Errorf("catalog default limits not applied: %+v", l)
	}
	if !slices.Contains(fix.Outcomes, "limit") {
		t.Errorf("limit outcome not added: %v", fix.Outcomes)
	}
	if !slices.Contains(r.Nodes["ask_human"].Outcomes, "timeout") {
		t.Errorf("gate timeout outcome missing")
	}
	if got := r.Order[0]; got != "reproduce" {
		t.Errorf("order starts with %s", got)
	}
}

func TestModelDefaultsInherited(t *testing.T) {
	cfg := loadCfg(t)
	f := loadFlow(t, "testdata/good.yaml")
	model, alternate := cfg.Catalog.Planner.Model, f.Spec.Nodes["review"].Model
	f.Spec.Nodes["fix"].LLM.Model = model
	// Exercise optional fallback inheritance explicitly; the deployed catalog
	// intentionally has no fallback policy.
	cfg.Catalog.Models[model].LLM = &flow.LLMConfig{
		Fallbacks: []string{alternate},
		OnLimit: map[string]*flow.OnLimit{
			flow.LimitRateLimited: {Action: flow.ActRetry, Max: 3, Then: flow.ActFallback},
		},
	}
	r := Resolve(f, cfg)
	if issues := Validate(r, cfg); len(issues) != 0 {
		t.Fatalf("fallback fixture should validate: %v", issues)
	}
	fix := r.Nodes["fix"].LLM
	if fix.Model != model || len(fix.Fallbacks) != 1 || fix.Fallbacks[0] != alternate {
		t.Errorf("model defaults not applied: %+v", fix)
	}
	if got := fix.OnLimit[flow.LimitRateLimited]; got == nil || got.Action != flow.ActRetry || got.Max != 3 || got.Then != flow.ActFallback {
		t.Errorf("model on_limit not inherited: %+v", got)
	}
	if got := fix.OnLimit[flow.LimitBudgetExceeded]; got == nil || got.Action != flow.ActOutcome {
		t.Errorf("node on_limit lost during model inheritance: %+v", got)
	}
}

func TestValidationErrors(t *testing.T) {
	cfg := loadCfg(t)
	base, _ := os.ReadFile("testdata/good.yaml")
	cases := []struct {
		name, from, to, want string
	}{
		{"unknown target", "next: { pass: size_check, fail: fix }", "next: { pass: nowhere, fail: fix }", `unknown node "nowhere"`},
		{"missing transition", "next: { pass: size_check, fail: fix }", "next: { pass: size_check }", `outcome "fail" has no transition`},
		{"unknown model", "model: gpt-6-luna\n      grants: [\"repo/ai-flow-sandbox:read\"]", "model: gpt-9\n      grants: [\"repo/ai-flow-sandbox:read\"]", `unknown model "gpt-9"`},
		{"unbounded loop", "      max_visits: 3\n      on_exhausted: escalate\n", "", "unbounded loop"},
		{"bad cel", "run.diff.files_changed > 15", "run.diff.files_changed >", "CEL"},
		{"grant not allowed", `grants: ["repo/ai-flow-sandbox:write"]
      max_visits: 2`, `grants: ["repo/other:write"]
      max_visits: 2`, `unknown grant "repo/other"`},
		{"bad ref", "${{ nodes.reproduce.outputs.evidence }}", "${{ nodez.reproduce }}", `unknown root "nodez"`},
		{"unknown preset", "preset/code-review", "preset/nope", `unknown preset`},
		{"stray next", "next: { done: $success }", "next: { done: $success, oops: $fail }", `"oops" is not one of`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := string(base)
			if !strings.Contains(src, c.from) {
				t.Fatalf("fixture does not contain %q", c.from)
			}
			f, err := flow.Parse([]byte(strings.Replace(src, c.from, c.to, 1)))
			if err != nil {
				t.Fatal(err)
			}
			issues := Validate(Resolve(f, cfg), cfg)
			for _, i := range issues {
				if i.Severity == Error && strings.Contains(i.String(), c.want) {
					return
				}
			}
			t.Errorf("want error containing %q, got %v", c.want, issues)
		})
	}
}

func TestValidateActionStepModel(t *testing.T) {
	const configured = "fixture-summary-model"
	cfg := &config.Config{Catalog: config.Catalog{
		Models: map[string]*config.Model{configured: {Model: configured}},
		Grants: map[string]*config.Grant{"repo/fixture": {Kind: config.GrantGit}},
	}}
	const src = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: summarize-pr}
spec:
  repo: {grant: repo/fixture}
  start: summarize_pr
  nodes:
    summarize_pr:
      type: action
      action: open_pull_request
      with: {body: "Summarize the verified changes."}
      next: {done: $success}
`
	for _, tc := range []struct {
		name, model, field string
		wantError          bool
	}{
		{"unknown", "missing-summary-model", "model", true},
		{"configured", configured, "model", false},
		{"omitted", "", "model", false},
		{"unknown llm.model", "missing-summary-model", "llm.model", true},
		{"configured llm.model", configured, "llm.model", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(src))
			if err != nil {
				t.Fatal(err)
			}
			n := f.Spec.Nodes["summarize_pr"]
			if tc.field == "llm.model" {
				n.LLM = &flow.LLMConfig{Model: tc.model}
			} else {
				n.Model = tc.model
			}
			issues := Validate(Resolve(f, cfg), cfg)
			if !tc.wantError {
				if HasErrors(issues) {
					t.Fatalf("model %q should pass validation; got %v", tc.model, issues)
				}
				return
			}
			for _, i := range issues {
				if i.Severity == Error && i.Node == "summarize_pr" && i.Field == tc.field &&
					strings.Contains(i.Message, tc.model) && strings.Contains(i.Message, "select a configured model") {
					return
				}
			}
			t.Errorf("want validation error for summarize_pr naming unknown model %q; got %v", tc.model, issues)
		})
	}
}

func TestEvalCEL(t *testing.T) {
	ok, err := EvalCEL("run.diff.files_changed > 15", map[string]any{
		"run": map[string]any{"diff": map[string]any{"files_changed": float64(20)}},
	})
	if err != nil || !ok {
		t.Fatalf("got %v %v", ok, err)
	}
}

// A project's review budget raises every bounded fix/review step to at least
// its rounds, but never an action's limit.
func TestReviewRoundsRaiseMaxVisits(t *testing.T) {
	cfg := loadCfg(t)
	cfg.Projects["sandbox"].Spec.Review = &config.Review{Rounds: 8}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: rounds, project: sandbox }
spec:
  start: fix
  nodes:
    fix:
      type: agent
      model: gpt-6.1-sol
      prompt: fix
      outcomes: [done]
      max_visits: 3
      next: { done: review }
    review:
      type: llm
      model: gpt-6.1-sol
      prompt: review
      outcomes: [approve, changes]
      max_visits: 12
      next: { approve: ship, changes: fix }
    ship:
      type: action
      action: open_pull_request
      max_visits: 2
      next: { opened: $success }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := Resolve(f, cfg)
	if r.Nodes["fix"].MaxVisits != 8 || r.Nodes["review"].MaxVisits != 12 || r.Nodes["ship"].MaxVisits != 2 {
		t.Fatalf("max_visits fix=%d review=%d ship=%d", r.Nodes["fix"].MaxVisits, r.Nodes["review"].MaxVisits, r.Nodes["ship"].MaxVisits)
	}
}

func TestReviewRoundsSkipNonCycleNodes(t *testing.T) {
	cfg := loadCfg(t)
	cfg.Projects["sandbox"].Spec.Review = &config.Review{Rounds: 10}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: non-cycle-rounds, project: sandbox }
spec:
  start: investigate
  nodes:
    investigate:
      type: agent
      model: gpt-6.1-sol
      prompt: map repo
      outcomes: [done]
      max_visits: 2
      next: { done: fix }
    fix:
      type: agent
      model: gpt-6.1-sol
      prompt: fix
      outcomes: [done]
      max_visits: 3
      on_exhausted: report
      next: { done: review }
    review:
      type: llm
      model: gpt-6.1-sol
      prompt: review
      outcomes: [approve, changes]
      max_visits: 3
      on_exhausted: report
      next: { approve: $success, changes: fix }
    report:
      type: agent
      model: gpt-6.1-sol
      prompt: report failure
      outcomes: [done]
      max_visits: 1
      next: { done: $fail }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := Resolve(f, cfg)
	if r.Nodes["investigate"].MaxVisits != 2 {
		t.Errorf("non-cycle investigate raised to %d, want 2", r.Nodes["investigate"].MaxVisits)
	}
	if r.Nodes["report"].MaxVisits != 1 {
		t.Errorf("non-cycle report raised to %d, want 1", r.Nodes["report"].MaxVisits)
	}
	if r.Nodes["fix"].MaxVisits != 10 || r.Nodes["review"].MaxVisits != 10 {
		t.Errorf("cycle nodes should be raised to 10: fix=%d review=%d", r.Nodes["fix"].MaxVisits, r.Nodes["review"].MaxVisits)
	}
}
