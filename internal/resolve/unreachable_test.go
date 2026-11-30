package resolve

import (
	"slices"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/flow"
)

// wiring swaps the live step of shipTail for the given node.
func wiring(live string) string {
	return strings.Replace(implement+shipTail,
		"live: { type: action, action: wait_for_deploy, next: { deployed: soak, timeout: $fail } }",
		live, 1)
}

// A saved flow that routes only the old outcomes of a preset keeps validating:
// the preset's optional outcomes are dropped unless the flow routes them.
func TestOptionalPresetOutcomesAreDroppedWhenUnrouted(t *testing.T) {
	cfg := loadCfg(t)
	for _, c := range []struct {
		next string
		want bool
	}{
		{"{ deployed: soak, timeout: $fail }", false},
		{"{ deployed: soak, timeout: $fail, unreachable: $fail }", true},
	} {
		live := "live: { uses: preset/wait-for-deploy, next: " + c.next + " }"
		if got := deployIssues(t, wiring(live)); strings.Contains(got, "error") {
			t.Fatalf("next %s must validate:\n%s", c.next, got)
		}
		f, err := flow.Parse([]byte("apiVersion: ai-flow/v1alpha1\nkind: Flow\nmetadata: { name: d, project: sandbox }\nspec:\n" + wiring(live)))
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(Resolve(f, cfg).Nodes["live"].Outcomes, "unreachable"); got != c.want {
			t.Errorf("next %s: unreachable outcome = %v", c.next, got)
		}
	}
}

func TestDeployTriageMayConcludeInfrastructure(t *testing.T) {
	triage := func(next string) string {
		return strings.Replace(wiring("live: { type: action, action: wait_for_deploy, next: { deployed: soak, timeout: tri } }"),
			"    soak:", "    tri: { uses: preset/deploy-triage, model: gpt-6.1-sol, next: "+next+" }\n    soak:", 1)
	}
	if got := deployIssues(t, triage("{ diagnosed: revert }")); strings.Contains(got, "error") {
		t.Fatalf("legacy deploy-triage routing must validate:\n%s", got)
	}
	if got := deployIssues(t, triage("{ diagnosed: revert, infrastructure: $fail }")); strings.Contains(got, "error") {
		t.Fatalf("routing infrastructure must validate:\n%s", got)
	}
}
