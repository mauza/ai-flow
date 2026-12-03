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
		name, node string
		draft      bool
	}{
		{"direct_draft", "type: action, action: open_pull_request, with: {draft: true}", true},
		{"preset_draft", "uses: preset/open-draft", true},
		{"preset_override", "uses: preset/open-draft, with: {draft: false}", false},
		{"draft_omitted", "type: action, action: open_pull_request", false},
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

					// Decode permissively so main reaches the behavior assertion
					// even though its Review type does not yet know about drafts.
					if err := yaml.Unmarshal([]byte("drafts: false\n"), &project.Spec.Review); err != nil {
						t.Fatal(err)
					}
					issues := check.run(Resolve(f, cfg), cfg)
					if !tc.draft {
						if HasErrors(issues) {
							t.Errorf("non-draft path rejected: %v", issues)
						}
						return
					}
					for _, i := range issues {
						if i.Severity == Error && i.Node == "publish" && strings.Contains(strings.ToLower(i.Message), "draft") {
							return
						}
					}
					t.Errorf("review.drafts: false must reject the draft-opening publish node; got %v", issues)
				})
			}
		})
	}
}
