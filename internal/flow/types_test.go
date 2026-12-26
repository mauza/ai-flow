package flow

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDurationRoundTrip(t *testing.T) {
	for _, d := range []time.Duration{30 * time.Second, 90 * time.Second, 30 * time.Minute, 2 * time.Hour, 48 * time.Hour, 150 * time.Minute, 1500 * time.Millisecond} {
		b, err := json.Marshal(Duration{d})
		if err != nil {
			t.Fatal(err)
		}
		var back Duration
		if err := json.Unmarshal(b, &back); err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if back.Duration != d {
			t.Errorf("%v → %s → %v", d, b, back.Duration)
		}
	}
	var d Duration
	if err := json.Unmarshal([]byte(`"2d"`), &d); err != nil || d.Duration != 48*time.Hour {
		t.Errorf("2d → %v %v", d.Duration, err)
	}
}

func TestNodeIDsVisitBranchesBeforeTheJoin(t *testing.T) {
	f, err := Parse([]byte(`spec:
  start: checks
  nodes:
    checks: { type: parallel, branches: [lint, stats], join: gather }
    gather: { type: join, next: { done: report } }
    lint: { type: check, next: { pass: gather } }
    stats: { type: check, next: { pass: gather } }
    report: { type: llm, outcomes: [done], next: { done: $success } }
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.NodeIDs(), ","); got != "checks,lint,stats,gather,report" {
		t.Errorf("order %s", got)
	}
}

func TestParseRejectsOutcomesYAMLReadsAsBooleans(t *testing.T) {
	const flow = "spec:\n  start: a\n  nodes:\n    a: {%s}\n"
	for _, name := range []string{"yes", "no", "on", "off", "y", "n", "No", "True"} {
		for _, field := range []string{
			"outcomes: [%s]", "next: {%s: b}", "exit_codes: {0: %s}", "default: %s", "cases: [{when: x, outcome: %s}]",
		} {
			bare := fmt.Sprintf(flow, fmt.Sprintf(field, name))
			if _, err := Parse([]byte(bare)); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("line 4: write the outcome as %q", name)) {
				t.Errorf("%s: got %v", bare, err)
			}
			quoted := fmt.Sprintf(flow, fmt.Sprintf(field, strconv.Quote(name)))
			if _, err := Parse([]byte(quoted)); err != nil {
				t.Errorf("%s: %v", quoted, err)
			}
		}
	}
	// These keep their spelling, and real booleans are not outcomes.
	for _, body := range []string{"outcomes: [true, false]", "outcomes: [done], fail_fast: yes", "with: {default: no}", "outputs: {no: string}"} {
		if _, err := Parse([]byte(fmt.Sprintf(flow, body))); err != nil {
			t.Errorf("%s: %v", body, err)
		}
	}
	if _, err := Parse([]byte("spec:\n  defaults: {outcomes: [yes]}\n")); err == nil {
		t.Error("defaults: unquoted yes accepted")
	}
}
