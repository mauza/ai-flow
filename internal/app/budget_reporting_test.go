package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/store"
)

func TestAuditBudgetDisclosureInFinalReviews(t *testing.T) {
	const (
		claim = "Found duplicate tasks and stayed within budget."
		calls = "model calls: 9 used, limit 8"
		input = "input tokens: 100001 used, limit 100000"
	)
	a := setupImprovementApp(t, func(body string) string {
		switch {
		case strings.Contains(body, "Deterministic run facts"):
			return `{"grades":[{"rubric":"efficiency","pass":true,"reason":"` + claim + `"}]}`
		case strings.Contains(body, "went_well"):
			return `{"summary":"` + claim + `"}`
		default:
			return `{"headline":"Found duplicate tasks","checked":"` + claim + `"}`
		}
	})
	ctx := t.Context()
	const src = `apiVersion: ai-flow/v1alpha1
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
`
	model := a.Cfg.Current().Catalog.Models["gpt-6.1-sol"]
	setLimits := func(calls, input int) {
		model.LLM = &flow.LLMConfig{Limits: &flow.Limits{ModelCalls: &calls, InputTokens: &input}}
	}
	if _, err := a.Store.SaveFlow(ctx, &store.FlowVersion{Name: "audit", Project: "sandbox", YAML: src}); err != nil {
		t.Fatal(err)
	}
	for _, over := range []bool{true, false} {
		name := "equal_to_limits"
		if over {
			name = "exceeds_both_limits"
		}
		t.Run(name, func(t *testing.T) {
			setLimits(8, 100000)
			run, err := a.Engine.CreateRun(ctx, "audit", 0, "")
			if err != nil {
				t.Fatal(err)
			}
			setLimits(16, 200000) // final reporting must use the limits at admission
			// Put the overrun beyond the notification model's run-record prefix.
			for range 22 {
				v, err := a.Store.AddVisit(ctx, run.ID, "investigate", "llm")
				if err != nil {
					t.Fatal(err)
				}
				if err := a.Store.UpdateVisit(ctx, run.ID, v.Seq, map[string]any{"status": store.VisitError, "log_tail": strings.Repeat("x", 3000)}); err != nil {
					t.Fatal(err)
				}
			}
			v, err := a.Store.AddVisit(ctx, run.ID, "investigate", "llm")
			if err != nil {
				t.Fatal(err)
			}
			nCalls, nInput := 8, 100000
			if over {
				nCalls, nInput = 9, 100001
			}
			if err := a.Store.UpdateVisit(ctx, run.ID, v.Seq, map[string]any{
				"status": store.VisitSucceeded, "outcome": "found", "summary": claim, "llm_calls": nCalls, "tokens_in": nInput,
			}); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.SetRunState(ctx, run, store.RunSucceeded, "", store.Now()); err != nil {
				t.Fatal(err)
			}
			check := func(surface, finding, wantFinding, disclosure string) {
				t.Helper()
				if !strings.Contains(finding, wantFinding) {
					t.Errorf("%s lost %q: %q", surface, wantFinding, finding)
				}
				if over {
					for _, want := range []string{calls, input, "contradict"} {
						if !strings.Contains(disclosure, want) {
							t.Errorf("%s missing %q: %q", surface, want, disclosure)
						}
					}
				} else if strings.Contains(disclosure, "budget overrun") {
					t.Errorf("%s flagged an in-bound finding: %q", surface, disclosure)
				}
			}
			retro, err := a.retro(ctx, run, "gpt-6.1-sol", "")
			if err != nil {
				t.Fatal(err)
			}
			check("retro", retro.Summary, claim, retro.Summary)
			if _, err := a.GradeRunSync(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			grades, err := a.Store.ListRunGrades(ctx, store.GradeFilter{RunID: run.ID, Rubric: "efficiency"})
			if err != nil || len(grades) != 1 {
				t.Fatalf("expected one stored efficiency grade, got %v (%v)", grades, err)
			}
			check("grade", grades[0].Reason, claim, grades[0].Reason)
			report := a.report(ctx, run, ResultShipped)
			check("report", report.Headline, "Found duplicate tasks", report.BudgetOverrun)

			// A successful audit that did not ship anything is reported in the digest.
			a.Cfg.Current().Projects[run.Project].Spec.Notify = &config.ProjectNotify{Summaries: true}
			a.reportRun(ctx, run)
			raw, err := a.Store.GetKV(ctx, kvReport(run.Project, run.ID))
			if err != nil {
				t.Fatal(err)
			}
			var quiet RunReport
			if err := json.Unmarshal([]byte(raw), &quiet); err != nil {
				t.Fatal(err)
			}
			line := digestRunLine(quiet, 110)
			check("digest", line, "audit", line)
		})
	}
}
