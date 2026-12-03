package resolve

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"sigs.k8s.io/yaml"
)

func TestProjectNoDraftValidation(t *testing.T) {
	cfg := loadCfg(t)
	project := cfg.Projects["sandbox"]
	project.Spec.Planner.RequirePRMerge = false // No-draft is independent of merge delivery.
	// Inherit the draft flag so validation must inspect the resolved action.
	preset := *cfg.Catalog.Presets["open-pull-request"]
	preset.With = map[string]any{"draft": true}
	cfg.Catalog.Presets["open-draft"] = &preset
	cfg.Catalog.Templates["publish"] = &config.FlowTemplate{
		Start: "pr", Outcomes: []string{"done"},
		Nodes: map[string]*flow.Node{"pr": {Uses: "preset/open-draft", Next: map[string]string{"done": "$out.done"}}},
	}

	const src = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: publish, project: sandbox}
spec:
  start: route
  nodes:
    route: {type: switch, cases: [{when: 'true', outcome: publish}], default: stop, next: {publish: publish, stop: $fail}}
    publish: {%s, next: {done: $success}}
`
	for _, tc := range []struct {
		name, node, rejectedNode string
	}{
		{"direct_draft", "type: action, action: open_pull_request, with: {draft: true}", "publish"},
		{"preset_draft", "uses: preset/open-draft", "publish"},
		{"template_draft", "uses: template/publish", "publish_pr"},
		{"dynamic_draft", "type: action, action: open_pull_request, with: {draft: '${{ task.title ?? false }}'}", "publish"},
		{"preset_override", "uses: preset/open-draft, with: {draft: false}", ""},
		{"string_false", "type: action, action: open_pull_request, with: {draft: 'false'}", ""},
		{"draft_omitted", "type: action, action: open_pull_request", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(fmt.Sprintf(src, tc.node)))
			if err != nil {
				t.Fatal(err)
			}
			for _, check := range []struct {
				name string
				run  func(*Resolved, *config.Config) []Issue
			}{{"saved", Validate}, {"planned", ValidatePlanned}} {
				t.Run(check.name, func(t *testing.T) {
					project.Spec.Review = nil
					if issues := check.run(Resolve(f, cfg), cfg); HasErrors(issues) {
						t.Fatalf("must validate with the draft policy unset: %v", issues)
					}

					var allow = true
					project.Spec.Review = &config.Review{Drafts: &allow}
					if issues := check.run(Resolve(f, cfg), cfg); HasErrors(issues) {
						t.Fatalf("must validate when drafts are explicitly allowed: %v", issues)
					}

					if err := yaml.UnmarshalStrict([]byte("drafts: false\n"), &project.Spec.Review); err != nil {
						t.Fatal(err)
					}
					issues := check.run(Resolve(f, cfg), cfg)
					if tc.rejectedNode == "" {
						if HasErrors(issues) {
							t.Errorf("non-draft path rejected: %v", issues)
						}
						return
					}
					for _, i := range issues {
						if i.Severity == Error && i.Node == tc.rejectedNode && i.Field == "with.draft" && strings.Contains(i.Message, `"Not verified"`) && strings.Contains(i.Message, "$fail") {
							return
						}
					}
					t.Errorf("review.drafts: false must explain how to repair %s; got %v", tc.rejectedNode, issues)
				})
			}
		})
	}
}
