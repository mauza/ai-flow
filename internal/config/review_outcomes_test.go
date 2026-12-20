package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
)

// A diff-only LLM security reviewer returned needs_context on 7 of 21 prod
// visits (the diff was truncated), and planned joins had no case for it, so
// those runs failed. The reviewer must read the repository itself.
func TestSecurityReviewReadsTheRepository(t *testing.T) {
	p := loadCatalog(t).Catalog.Presets["security-review"]
	if p == nil {
		t.Fatal("missing preset security-review")
	}
	if p.Type != flow.TypeAgent {
		t.Fatalf("security-review is %s; want a read-only agent with repo access", p.Type)
	}
	if !strings.Contains(p.Prompt, "git diff origin/${{ run.base }}...HEAD") || !strings.Contains(p.Prompt, "Do not edit") {
		t.Error("security-review prompt must inspect the branch diff read-only")
	}
	// Saved flows route these three outcomes; keep them.
	if !slices.Equal(p.Outcomes, []string{"approve", "changes", "needs_context"}) {
		t.Errorf("outcomes = %v", p.Outcomes)
	}
}

// Verify/require tasks whose behaviour already held failed at
// write-failing-test cannot_reproduce even after committing a passing
// regression. already_met is optional so saved flows still validate.
func TestWriteFailingTestAlreadyMet(t *testing.T) {
	cfg := loadCatalog(t)
	for _, c := range []struct {
		next string
		want bool
	}{
		{"{ reproduced: $success, cannot_reproduce: $fail }", false},
		{"{ reproduced: $success, cannot_reproduce: $fail, already_met: $success }", true},
	} {
		f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: guard, project: sandbox }
spec:
  start: pin
  nodes:
    pin:
      uses: preset/write-failing-test
      model: ` + cfg.Catalog.Planner.Model + `
      grants: [repo/ai-flow-sandbox:write]
      next: ` + c.next + `
`))
		if err != nil {
			t.Fatal(err)
		}
		r := resolve.Resolve(f, cfg)
		for _, is := range resolve.Validate(r, cfg) {
			if is.Severity == "error" {
				t.Errorf("next %s: %s", c.next, is)
			}
		}
		if got := slices.Contains(r.Nodes["pin"].Outcomes, "already_met"); got != c.want {
			t.Errorf("next %s: already_met outcome = %v, want %v", c.next, got, c.want)
		}
	}
}
