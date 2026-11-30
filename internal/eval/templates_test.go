package eval

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
)

// Exercise the actual parser/resolver/validator, without launching nodes or
// connecting to endpoints. Fixtures intentionally use non-runnable resources.
func TestTemplatesValidate(t *testing.T) {
	const root = "../../examples/templates"
	cfg, err := config.Load(filepath.Join(root, "config"))
	if err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(root, "*.yaml"))
	if err != nil || len(paths) != 4 {
		t.Fatalf("want four templates: %v %v", paths, err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			f, err := flow.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			for _, issue := range resolve.Validate(resolve.Resolve(f, cfg), cfg) {
				t.Error(issue)
			}
		})
	}
}

// An outage is not a bad release: the release pipeline answers unreachable by
// probing again (bounded) and then reporting, and never by a rollback or revert.
func TestReleasePipelineRoutesUnreachableToAReport(t *testing.T) {
	const root = "../../examples/templates"
	cfg, err := config.Load(filepath.Join(root, "config"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, "release-pipeline.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := flow.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	n := resolve.Resolve(f, cfg).Nodes
	for _, c := range []struct{ node, outcome, to string }{
		{"live", "unreachable", "live"},
		{"live", "exhausted", "unreachable_report"},
		{"restored", "unreachable", "unreachable_report"},
		{"triage", "infrastructure", "unreachable_report"},
	} {
		got := n[c.node].OnExhausted
		if c.outcome != "exhausted" {
			got = n[c.node].Next[c.outcome]
		}
		if got != c.to {
			t.Errorf("%s %s routes to %q, want %q", c.node, c.outcome, got, c.to)
		}
	}
	if next := n["unreachable_report"].Next; len(next) != 1 || next["done"] != flow.Fail {
		t.Errorf("the report must end the run without a revert: %v", next)
	}
}
