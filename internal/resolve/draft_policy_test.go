package resolve

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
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
		{"merge-ready-string", "review: {drafts: false}", `"false"`, false},
		{"reachable-draft", "review: {drafts: false}", "true", true},
		{"templated", "review: {drafts: false}", `'${{ task.title }}'`, true},
		{"unknown-string", "review: {drafts: false}", `"no"`, true},
		{"list", "review: {drafts: false}", `[false]`, true},
		{"null", "review: {drafts: false}", "null", true},
		{"policy-unset", "review: {}", "true", false},
		{"drafts-allowed", "review: {drafts: true}", "true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project.Spec.Review = nil
			if err := yaml.UnmarshalStrict([]byte(tc.review), &project.Spec); err != nil {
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

func TestNoDraftPolicyAfterExpansion(t *testing.T) {
	cfg := loadCfg(t)
	var drafts bool
	cfg.Projects["sandbox"].Spec.Review = &config.Review{Drafts: &drafts}
	cfg.Catalog.Presets["draft-pr"] = &config.Preset{Node: flow.Node{
		Type: flow.TypeAction, Action: "open_pull_request", With: map[string]any{"draft": true},
	}}
	cfg.Catalog.Templates["publish"] = &config.FlowTemplate{
		Start: "send", Outcomes: []string{"done"}, Nodes: map[string]*flow.Node{
			"send": {Uses: "preset/draft-pr", Next: map[string]string{"done": "$out.done"}},
		},
	}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: deliver, project: sandbox}
spec:
  start: deliver
  nodes:
    deliver: {uses: template/publish, next: {done: $success}}
`))
	if err != nil {
		t.Fatal(err)
	}
	issues := Validate(Resolve(f, cfg), cfg)
	if len(issues) != 1 || issues[0].Node != "deliver_send" || issues[0].Field != "with.draft" || issues[0].Severity != Error {
		t.Fatalf("expected draft error on the expanded preset action: %v", issues)
	}
	// Replacing the preset's with map removes its inherited draft flag.
	cfg.Catalog.Templates["publish"].Nodes["send"].With = map[string]any{"title": "Ready"}
	if issues := Validate(Resolve(f, cfg), cfg); HasErrors(issues) {
		t.Fatalf("expected the effective settings to allow merge-ready delivery: %v", issues)
	}
}
