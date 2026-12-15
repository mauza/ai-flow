package resolve

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/flow"
)

func TestModelCallCapValidation(t *testing.T) {
	for _, field := range []string{"model_calls", "input_tokens"} {
		t.Run(field, func(t *testing.T) {
			for _, tc := range []struct {
				name, kind, value, wantIssue string
				wantParseError               bool
			}{
				{name: "omitted", kind: "agent"},
				{name: "positive", kind: "agent", value: "1"},
				{name: "zero", kind: "agent", value: "0", wantIssue: "must be a positive integer"},
				{name: "negative", kind: "agent", value: "-1", wantIssue: "must be a positive integer"},
				{name: "fractional", kind: "agent", value: "1.5", wantParseError: true},
				{name: "string", kind: "agent", value: `"2"`, wantParseError: true},
				{name: "llm_omitted", kind: "llm"},
				{name: "llm_positive", kind: "llm", value: "1"},
				{name: "llm_zero", kind: "llm", value: "0", wantIssue: "must be a positive integer"},
				{name: "llm_negative", kind: "llm", value: "-1", wantIssue: "must be a positive integer"},
				{name: "llm_fractional", kind: "llm", value: "1.5", wantParseError: true},
				{name: "llm_string", kind: "llm", value: `"2"`, wantParseError: true},
				{name: "gate_unsupported", kind: "gate", value: "1", wantIssue: "only supported on llm and agent nodes"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := loadCfg(t)
					capField := ""
					if tc.value != "" {
						capField = ", " + field + ": " + tc.value
					}
					f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: model-cap, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: ` + tc.kind + `
      model: ` + cfg.Catalog.Planner.Model + `
      prompt: Work
      llm: {limits: {tokens: 1000` + capField + `}}
      outcomes: [done]
      next: {done: $success}
`))
					if tc.wantParseError {
						if err == nil || !strings.Contains(err.Error(), field) {
							t.Fatalf("expected parse error for %s, got %v", field, err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					issues := Validate(Resolve(f, cfg), cfg)
					if tc.wantIssue == "" {
						if HasErrors(issues) {
							t.Fatalf("unexpected validation errors: %v", issues)
						}
						return
					}
					for _, i := range issues {
						if i.Severity == Error && i.Node == "work" && i.Field == "llm.limits."+field && i.Message == tc.wantIssue {
							return
						}
					}
					t.Fatalf("expected %s error %q, got %v", field, tc.wantIssue, issues)
				})
			}
		})
	}
}

func TestModelCallCapRejectsAutoSelectedDirectHarness(t *testing.T) {
	cfg := antigravityTestConfig(t)
	cfg.Catalog.Models["gemini-4-neon-high"].LLM = &flow.LLMConfig{Limits: &flow.Limits{ModelCalls: new(3)}}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: model-cap, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: agent
      model: gemini-4-neon-high
      prompt: Work
      outcomes: [done]
      next: {done: $success}
`))
	if err != nil {
		t.Fatal(err)
	}
	issues := Validate(Resolve(f, cfg), cfg)
	for _, i := range issues {
		if i.Severity == Error && i.Node == "work" && i.Field == "llm.limits.model_calls" && strings.Contains(i.Message, "antigravity") {
			return
		}
	}
	t.Fatalf("expected a model_calls issue for antigravity, got %v", issues)
}
