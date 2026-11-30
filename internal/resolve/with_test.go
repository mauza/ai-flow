package resolve

import (
	"strings"
	"testing"
)

func withFlow(with string) string {
	return `  start: q
  nodes:
    q:
      type: action
      action: query_metrics
      with:
` + with + `
      next: { ok: $success, alert: $success, unavailable: $success }
`
}

// A literal with value the action cannot decode is an issue the planner sees
// and repairs, not a failure after the run has spent its tokens.
func TestValidateActionWithShapes(t *testing.T) {
	cases := []struct {
		name, with, want string // want empty: no error
	}{
		{"object list", `        queries: [{name: rate, query: "up", max: 1}]`, ""},
		{"string list is normalized", `        queries: ["up", "sum(rate(x[5m]))"]`, ""},
		{"json text", `        queries: '[{"name":"n","query":"up"}]'`, ""},
		{"templated is checked at run time", `        queries: ${{ nodes.q.outputs.x ?? "[]" }}`, ""},
		{"empty list text", `        queries: "[]"`, ""},
		{"empty yaml list", `        queries: []`, ""},
		{"number in list", `        queries: [1]`, `node q.with.queries: queries[0]: want a PromQL string or {name, query, max}`},
		{"missing query", `        queries: [{name: rate}]`, `node q.with.queries: queries[0]: query is empty`},
		{"prose", `        queries: five xx rate`, `node q.with.queries: queries: want a JSON list`},
	}
	for _, c := range cases {
		_, issues := validateYAML(t, withFlow(c.with))
		all := strings.Join(issues, "\n")
		if c.want == "" {
			if strings.Contains(all, "with.queries") {
				t.Errorf("%s: unexpected issue:\n%s", c.name, all)
			}
		} else if !strings.Contains(all, c.want) {
			t.Errorf("%s: missing %q in:\n%s", c.name, c.want, all)
		}
	}
}

func TestValidateActionWithScalars(t *testing.T) {
	_, issues := validateYAML(t, `  start: m
  nodes:
    m:
      type: action
      action: merge_pull_request
      with: { method: fast-forward }
      outcomes: [merged, conflict, blocked]
      next: { merged: h, conflict: $fail, blocked: $fail, timeout: $fail }
    h:
      type: action
      action: check_health
      with: { duration: soon, sustain: 90s }
      next: { healthy: $success, degraded: $fail, timeout: $fail }
`)
	all := strings.Join(issues, "\n")
	for _, want := range []string{
		`node m.with.method: "fast-forward" is not a merge method (merge, squash or rebase)`,
		`node h.with.duration:`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	if strings.Contains(all, "with.sustain") {
		t.Errorf("90s is valid:\n%s", all)
	}
}
