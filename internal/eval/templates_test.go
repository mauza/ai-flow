package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/tmpl"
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
		{"restored", "timeout", "rollback_unconfirmed_report"},
		{"restored", "unreachable", "rollback_unreachable_report"},
		{"triage", "infrastructure", "infrastructure_report"},
	} {
		got := n[c.node].OnExhausted
		if c.outcome != "exhausted" {
			got = n[c.node].Next[c.outcome]
		}
		if got != c.to {
			t.Errorf("%s %s routes to %q, want %q", c.node, c.outcome, got, c.to)
		}
	}
	// Each report ends the run without a revert and states observed facts, not a cause.
	for id, facts := range map[string][]string{
		"unreachable_report":          {"Last errors", "No rollback ran", "not established", "unconfirmed", "Check production"},
		"rollback_unconfirmed_report": {"could not confirm", "before considering a source revert"},
		"rollback_unreachable_report": {"previous release", "Last errors", "does not prove", "unconfirmed", "Check production"},
		"infrastructure_report":       {"nodes.triage.outputs.cause", "not a confirmed cause", "unconfirmed", "Check production"},
	} {
		if next := n[id].Next; len(next) != 1 || next["done"] != flow.Fail {
			t.Errorf("%s must end the run without a revert: %v", id, next)
		}
		body, _ := n[id].With["body"].(string)
		for _, f := range facts {
			if !strings.Contains(body, f) {
				t.Errorf("%s lacks %q", id, f)
			}
		}
		if strings.Contains(body, "not caused by this release") {
			t.Errorf("%s asserts a cause the probes cannot establish", id)
		}
	}
}

func TestReleasePipelineRoutesOptionalQAGaps(t *testing.T) {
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
	const gap = "- On-screen keyboard dismissal: headless Chromium does not show a native keyboard."
	for _, tc := range []struct{ unit, qa, missing, want string }{
		{"pass", "passed", "", "open_pr"},
		{"pass", "blocked_harness", gap, "open_pr_unverified"},
		{"pass", "blocked_harness", "", flow.Fail},
		{"pass", "blocked", "", flow.Fail},
		{"pass", "defects", "", "implement"},
		{"fail", "blocked_harness", gap, "implement"},
	} {
		t.Run(tc.unit+"/"+tc.qa+"/"+tc.want, func(t *testing.T) {
			ctx := map[string]any{"nodes": map[string]any{
				"qa":        map[string]any{"outcome": tc.qa, "outputs": map[string]any{"not_verified": tc.missing}},
				"unit":      map[string]any{"outcome": tc.unit},
				"implement": map[string]any{"outputs": map[string]any{"summary_of_change": "Implemented the change."}},
			}}
			if n["qa"].Next[tc.qa] != "verified" {
				t.Fatalf("QA %s bypasses the verification join", tc.qa)
			}
			join := n["verified"]
			outcome := join.Default
			for _, c := range join.Cases {
				match, err := resolve.EvalCEL(c.When, ctx)
				if err != nil {
					t.Fatal(err)
				}
				if match {
					outcome = c.Outcome
					break
				}
			}
			if got := join.Next[outcome]; got != tc.want {
				t.Fatalf("join routed to %q, want %q", got, tc.want)
			}
			if tc.want == "open_pr_unverified" {
				pr := n[tc.want]
				body, missing := tmpl.Render(pr.With["body"].(string), ctx)
				if len(missing) != 0 || !strings.Contains(body, "## Not verified\n"+gap) {
					t.Fatalf("PR body dropped the QA gap: %q (missing %v)", body, missing)
				}
				if pr.With["draft"] != nil || pr.Next["done"] != "ci" || n["ci"].Next["passed"] != "deploy" {
					t.Fatal("optional QA gap must use non-draft delivery with the usual CI gate")
				}
			}
		})
	}
}
