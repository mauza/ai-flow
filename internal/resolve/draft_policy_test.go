package resolve

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/flow"
)

func TestPlannedNoDraftPolicy(t *testing.T) {
	cfg := loadCfg(t)
	project := cfg.Projects["sandbox"]
	// Keep require_pr_merge off: the no-draft policy must work independently.
	project.Spec.Planner.RequirePRMerge = false
	const src = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: deliver, project: sandbox}
spec:
  start: review
  nodes:
    review: {type: gate, prompt: 'Approve delivery?', outcomes: [approved, not_verified], next: {approved: publish, not_verified: $fail}}
    publish: {type: action, action: open_pull_request, with: {draft: false}, next: {done: ci}}
    ci: {type: action, action: wait_for_checks, next: {passed: merge, failed: $fail, none: $fail, timeout: $fail}}
    merge: {type: action, action: merge_pull_request, next: {merged: $success, conflict: $fail, blocked: $fail, timeout: $fail}}
`
	for _, tc := range []struct {
		name, review, draft string
		reject              bool
	}{
		{"merge-ready", "review: {drafts: false}", "false", false},
		{"reachable-draft", "review: {drafts: false}", "true", true},
		{"policy-unset", "review: {}", "true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Decode non-strictly so the regression runs before the setting exists.
			project.Spec.Review = nil
			if err := yaml.Unmarshal([]byte(tc.review), &project.Spec); err != nil {
				t.Fatal(err)
			}
			f, err := flow.Parse([]byte(strings.Replace(src, "draft: false", "draft: "+tc.draft, 1)))
			if err != nil {
				t.Fatal(err)
			}
			issues := ValidatePlanned(Resolve(f, cfg), cfg)
			if !tc.reject {
				if HasErrors(issues) {
					t.Fatalf("expected a valid flow, got %v", issues)
				}
				return
			}
			for _, issue := range issues {
				if issue.Severity == Error && issue.Node == "publish" && strings.Contains(strings.ToLower(issue.Message), "draft") {
					return
				}
			}
			t.Fatalf("expected a draft-policy error on reachable node publish, got %v", issues)
		})
	}
}
