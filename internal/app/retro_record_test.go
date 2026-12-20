package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// A run review sees the instructions each step ran with (presets are only
// named in the flow YAML), from the run's pinned snapshot.
func TestRunRecordHasPinnedStepInstructions(t *testing.T) {
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	a := &App{Cfg: cfg, Store: st, Hub: hub.New(), Engine: engine.New(cfg, st, nil, hub.New(), nil)}
	if _, err := st.SaveFlow(ctx, &store.FlowVersion{Name: "f", Project: "sandbox", YAML: `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: f, project: sandbox }
spec:
  start: review
  nodes:
    review:
      uses: preset/code-review
      model: gpt-6.1-sol
      next: { approve: $success, changes: $fail }
`}); err != nil {
		t.Fatal(err)
	}
	run, err := a.Engine.CreateRun(ctx, "f", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddVisit(ctx, run.ID, "review", "llm"); err != nil {
		t.Fatal(err)
	}
	pinned := cfg.Catalog.Presets["code-review"].Prompt
	cfg.Catalog.Presets["code-review"].Prompt = "changed after the run started"
	rec, err := a.runRecord(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec, "## Instructions the steps ran with") || !strings.Contains(rec, strings.TrimSpace(pinned)[:60]) {
		t.Fatalf("record lacks the pinned instructions:\n%s", rec)
	}
}

func TestAuditInvestigationBudgetReporting(t *testing.T) {
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	a := &App{Cfg: cfg, Store: st, Hub: hub.New(), Engine: engine.New(cfg, st, nil, hub.New(), nil)}
	if _, err := st.SaveFlow(ctx, &store.FlowVersion{Name: "audit", Project: "sandbox", YAML: `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: audit, project: sandbox }
spec:
  start: investigate
  nodes:
    investigate:
      type: llm
      model: gpt-6.1-sol
      prompt: Investigate the audit finding.
      outcomes: [found]
      next: { found: $success }
      llm:
        limits: { model_calls: 8, input_tokens: 100000 }
`}); err != nil {
		t.Fatal(err)
	}

	const finding = "Audit finding: stale tasks were queued twice."
	const underBudget = "Used 4 model calls; well under the 8-call and 100,000-input-token limits."
	for _, tc := range []struct {
		name         string
		calls, input int64
		usageClaim   string
		wantOverrun  string
	}{
		{"calls_only", 9, 40000, underBudget, "model calls: 9 used, limit 8"},
		{"input_tokens_only", 4, 100001, underBudget, "input tokens: 100001 used, limit 100000"},
		{"below_both", 4, 40000, underBudget, ""},
		{"equal_to_both", 8, 100000, "Used 8 model calls and 100,000 input tokens; reached both limits.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, err := a.Engine.CreateRun(ctx, "audit", 0, "")
			if err != nil {
				t.Fatal(err)
			}
			pinned, err := a.Engine.PinnedResolved(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			node := pinned.Nodes["investigate"]
			if node == nil {
				t.Fatal("fixture did not pin the investigation node")
			}
			limits := node.LLM.Limits
			if limits.ModelCalls == nil || *limits.ModelCalls != 8 || limits.InputTokens == nil || *limits.InputTokens != 100000 {
				t.Fatal("fixture did not pin the 8-call and 100,000-input-token limits")
			}
			visit, err := st.AddVisit(ctx, run.ID, "investigate", "llm")
			if err != nil {
				t.Fatal(err)
			}
			if err := st.UpdateVisit(ctx, run.ID, visit.Seq, map[string]any{
				"status": store.VisitSucceeded, "outcome": "found", "summary": finding + " " + tc.usageClaim,
				"outputs": `{"evidence":"Two queue entries share the same task ID."}`,
				"model":   "gpt-6.1-sol", "llm_calls": tc.calls, "tokens_in": tc.input, "tokens_out": 500,
			}); err != nil {
				t.Fatal(err)
			}
			record, err := a.runRecord(ctx, run)
			if err != nil {
				t.Fatal(err)
			}
			// Check the visit, not the flow YAML, which already lists the limits.
			_, steps, ok := strings.Cut(record, "## Steps, in order\n")
			if !ok {
				t.Fatalf("record has no steps:\n%s", record)
			}
			for _, want := range []string{"investigate (llm, visit 1): succeeded", "found\n", finding, "Two queue entries share the same task ID."} {
				if !strings.Contains(steps, want) {
					t.Errorf("completed finding lost %q:\n%s", want, steps)
				}
			}
			if tc.wantOverrun == "" {
				for _, want := range []string{
					fmt.Sprintf("%d calls, %d in / 500 out tokens", tc.calls, tc.input),
					"summary: " + finding + " " + tc.usageClaim + "\n",
				} {
					if !strings.Contains(steps, want) {
						t.Errorf("in-bound reporting changed; missing %q:\n%s", want, steps)
					}
				}
				if strings.Contains(strings.ToLower(steps), "budget overrun") {
					t.Errorf("in-bound visit reported as over budget:\n%s", steps)
				}
				return
			}
			if want := "budget overrun: " + tc.wantOverrun; !strings.Contains(strings.ToLower(steps), want) {
				t.Errorf("expected overrun with observed and pinned values (%q):\n%s", want, steps)
			}
			if strings.Contains(steps, "summary: "+finding+" "+underBudget+"\n") {
				t.Errorf("over-budget visit reproduces the unqualified compliance claim:\n%s", steps)
			}
		})
	}
}
