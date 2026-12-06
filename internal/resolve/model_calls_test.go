package resolve

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/flow"
)

func TestModelCallCapValidation(t *testing.T) {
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
		{name: "non_agent", kind: "llm", value: "2", wantIssue: "only supported on agent nodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadCfg(t)
			capField := ""
			if tc.value != "" {
				capField = ", model_calls: " + tc.value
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
				if err == nil || !strings.Contains(err.Error(), "model_calls") {
					t.Fatalf("expected parse error for model_calls, got %v", err)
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
				if i.Severity == Error && i.Node == "work" && i.Field == "llm.limits.model_calls" && i.Message == tc.wantIssue {
					return
				}
			}
			t.Fatalf("expected model_calls error %q, got %v", tc.wantIssue, issues)
		})
	}
}
