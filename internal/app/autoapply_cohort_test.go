package app

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/planner"
	"github.com/mauza/ai-flow/internal/store"
)

func TestAutoApplyCohorts(t *testing.T) {
	for _, kind := range []string{TargetPreset, TargetPlanner} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			a := setupImprovementApp(t, func(string) string { return "" })
			setAutoApply(t, a, "auto_apply: true\nauto_apply_max_per_day: 5\n")
			name := "code-review"
			if kind == TargetPlanner {
				name = "guidance" // empty guidance is a known prior version
			}
			before, _ := currentTargetText(a.Cfg.Current(), kind, name)
			p := &store.ImprovementProposal{ID: "cohorts", TargetKind: kind, Target: name, Theme: evaluationTheme,
				BeforeText: before, AfterText: before + "\nCite file lines."}
			p.BeforeHash, p.AfterHash = promptHash(p.BeforeText), promptHash(p.AfterText)
			if err := a.Store.CreateProposal(ctx, p); err != nil {
				t.Fatal(err)
			}
			base := store.Now() - time.Hour.Milliseconds()
			key := TargetKey(kind, name)
			g := evaluationGrade{key, p.BeforeHash, store.RunSucceeded, 100, true}
			seedEvaluationRun(t, a, "old", base, base+1, g, true)
			seedEvaluationRun(t, a, "baseline-a", base+1, base+2, g, true)
			seedEvaluationRun(t, a, "baseline-b", base+1, base+2, g, true)
			if !a.autoApplyProposal(ctx, p) {
				t.Fatal("auto-apply failed")
			}
			c, err := a.Store.GetImprovementComparison(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			applied := mustGetAutoApplyProposal(t, a, p.ID)
			if c.TargetKind != kind || c.Target != name || c.BeforeHash != p.BeforeHash || c.AfterHash != p.AfterHash ||
				c.BeforeText != p.BeforeText || c.AfterText != applied.AfterText || c.AppliedAt != applied.DecidedAt || c.Window != evaluationN {
				t.Fatalf("unexpected apply evidence: %+v", c)
			}
			assertCohortRuns(t, c.Baseline, "baseline-b", "baseline-a")
			if b := c.Baseline[0]; !b.TargetedFailure || !b.Succeeded || b.Tokens == nil || *b.Tokens != 100 {
				t.Fatalf("unexpected baseline metrics: %+v", b)
			}

			at := c.AppliedAt
			g.hash = p.AfterHash
			seedEvaluationRun(t, a, "admitted-early", at-1, at+1, g, true)
			seedEvaluationRun(t, a, "not-graded", at+1, at+2, g, false)
			other := g
			other.key = TargetKey(kind, "other-target")
			seedEvaluationRun(t, a, "other-target", at+1, at+2, other, true)
			other.key, other.hash = key, p.BeforeHash
			seedEvaluationRun(t, a, "old-revision", at+1, at+2, other, true)
			// Legacy grades can name the same hash without verified admission.
			seedEvaluationRun(t, a, "legacy", at+1, at+2, g, true, true)
			g.tokens, g.status = 0, store.RunFailed
			seedEvaluationRun(t, a, "post-b", at+2, at+3, g, true)
			seedEvaluationRun(t, a, "post-a", at+2, at+3, g, true)
			seedEvaluationRun(t, a, "post-late", at+3, at+4, g, true)
			// Another rubric on the same run cannot consume another slot.
			if err := a.Store.UpsertRunGrades(ctx, []*store.RunGrade{{ID: "extra", RunID: "post-a", Rubric: "extra", Pass: true, CreatedAt: at + 4}}); err != nil {
				t.Fatal(err)
			}
			post, err := a.Store.ComparisonCandidates(ctx, c, at+10)
			if err != nil {
				t.Fatal(err)
			}
			assertCohortRuns(t, post, "post-a", "post-b")
			if post[0].Tokens != nil || post[0].Succeeded || !post[0].TargetedFailure {
				t.Fatalf("unexpected post metrics: %+v", post[0])
			}

			// A regrade changes the current findings but must not move the run out of the window.
			if err := a.Store.UpsertRunGrades(ctx, []*store.RunGrade{{ID: "post-b-regrade", RunID: "post-b", Rubric: "instruction_adherence", Pass: true, CreatedAt: at + 6}}); err != nil {
				t.Fatal(err)
			}
			post, err = a.Store.ComparisonCandidates(ctx, c, at+10)
			if err != nil {
				t.Fatal(err)
			}
			assertCohortRuns(t, post, "post-a", "post-b")
			if post[1].TargetedFailure || post[1].GradeID != "post-b-regrade" {
				t.Fatalf("candidate did not use the current grade: %+v", post[1])
			}
			if _, err := a.Store.SetGradeDisagreement(ctx, "post-b-regrade", true, "owner", "grade disputed"); err != nil {
				t.Fatal(err)
			}
			post, err = a.Store.ComparisonCandidates(ctx, c, at+10)
			if err != nil {
				t.Fatal(err)
			}
			assertCohortRuns(t, post, "post-a", "post-late")

			// A regrade doesn't rewrite the baseline snapshot.
			if err := a.Store.UpsertRunGrades(ctx, []*store.RunGrade{{ID: "new-grade", RunID: "baseline-b", Rubric: "instruction_adherence", Pass: true, CreatedAt: at + 1}}); err != nil {
				t.Fatal(err)
			}
			got, err := a.Store.GetImprovementComparison(ctx, p.ID)
			if err != nil || !reflect.DeepEqual(got, c) {
				t.Fatalf("baseline changed: %+v (%v)", got, err)
			}

			next := *p
			next.ID, next.BeforeText, next.BeforeHash = "overlap", applied.AfterText, p.AfterHash
			next.AfterText += " Include a summary."
			next.AfterHash = promptHash(next.AfterText)
			if err := a.Store.CreateProposal(ctx, &next); err != nil {
				t.Fatal(err)
			}
			if _, _, err := a.applyProposal(ctx, next.ID, autoAuthor, "", "", false, true); !errors.Is(err, store.ErrComparisonPending) {
				t.Fatalf("overlapping automatic edit: %v", err)
			}
			if mustGetAutoApplyProposal(t, a, next.ID).Status != store.ProposalPending {
				t.Fatal("blocked proposal did not stay pending")
			}
			assertEvaluationText(t, a, p, p.AfterText)
			if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, p, next.AfterText)); err != nil {
				t.Fatal(err)
			}
			if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, p, p.AfterText)); err != nil {
				t.Fatal(err)
			}
			got, err = a.Store.GetImprovementComparison(ctx, p.ID)
			if err != nil || !got.Superseded {
				t.Fatalf("manual edit-away-and-back should supersede the test: %+v (%v)", got, err)
			}
			post, err = a.Store.ComparisonCandidates(ctx, c, at+10) // also reject a stale comparison read
			if err != nil || len(post) != 0 {
				t.Fatalf("superseded evidence returned candidates: %+v (%v)", post, err)
			}
		})
	}
}

func configEditForCohort(t *testing.T, a *App, p *store.ImprovementProposal, text string) ConfigEdit {
	t.Helper()
	edit, err := buildTargetConfigEdit(a.Cfg.Current(), p.TargetKind, p.Target, text)
	if err != nil {
		t.Fatal(err)
	}
	return edit
}

func assertCohortRuns(t *testing.T, cohort []store.CohortRun, want ...string) {
	t.Helper()
	var got []string
	for _, run := range cohort {
		got = append(got, run.RunID)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cohort = %v, want %v", got, want)
	}
}

func TestAutoApplyCohortAdmission(t *testing.T) {
	ctx := t.Context()
	var a *App
	var planSawBefore bool
	a = setupImprovementApp(t, func(body string) string {
		planSawBefore = strings.Contains(body, "Original guidance.")
		if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, &store.ImprovementProposal{TargetKind: TargetPlanner, Target: "guidance"}, "New guidance.")); err != nil {
			t.Error(err)
		}
		return "```yaml\n" + `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {start: manual}
spec:
  start: review
  nodes:
    review:
      uses: preset/code-review
      model: gpt-6.1-sol
      next: {approve: $success, changes: $fail}
` + "```"
	})
	plannerTarget := &store.ImprovementProposal{TargetKind: TargetPlanner, Target: "guidance"}
	if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, plannerTarget, "Original guidance.")); err != nil {
		t.Fatal(err)
	}
	a.Planner = planner.New(a.Cfg, a.LLM, nil)
	task := &store.Task{ID: "cohort-admission", Project: "sandbox", Source: "manual", Title: "Cohort admission"}
	if err := a.CreateTask(ctx, task, false); err != nil {
		t.Fatal(err)
	}
	if err := a.planTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	task, err := a.Store.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != store.TaskFlowReady || !planSawBefore {
		t.Fatalf("plan fixture failed: %+v", task)
	}
	fv, err := a.Store.GetFlow(ctx, task.FlowName, 0)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := a.Store.PlanExposure(ctx, fv.Name, fv.Version)
	if err != nil || plan.VersionHash != promptHash("Original guidance.") {
		t.Fatalf("plan attributed at save rather than admission: %+v (%v)", plan, err)
	}

	p := seedAutoApplyCandidate(t, a, "preset-admission")
	oldRun, err := a.Engine.CreateRun(ctx, fv.Name, fv.Version, "")
	if err != nil {
		t.Fatal(err)
	}
	setAutoApply(t, a, "auto_apply: true\n")
	if !a.autoApplyProposal(ctx, p) {
		t.Fatal("auto-apply failed")
	}
	c, err := a.Store.GetImprovementComparison(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Admission in the same millisecond is intentionally ambiguous.
	time.Sleep(time.Until(time.UnixMilli(c.AppliedAt + 1)))
	newRun, err := a.Engine.CreateRun(ctx, fv.Name, fv.Version, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []*store.Run{oldRun, newRun} {
		visit, err := a.Store.AddVisit(ctx, run.ID, "review", "llm")
		if err != nil {
			t.Fatal(err)
		}
		// Match the start marker written when the broker hands the runner its prompt.
		if err := a.Store.UpdateVisit(ctx, run.ID, visit.Seq, map[string]any{"status": store.VisitRunning, "started_at": store.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.SetRunState(ctx, run, store.RunSucceeded, "", store.Now()); err != nil {
			t.Fatal(err)
		}
		run, err = a.Store.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.RecordRunFacts(ctx, run); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.UpsertRunGrades(ctx, []*store.RunGrade{{ID: run.ID + "-grade", RunID: run.ID, Rubric: "instruction_adherence", Pass: true}}); err != nil {
			t.Fatal(err)
		}
	}
	post, err := a.Store.ComparisonCandidates(ctx, c, store.Now())
	if err != nil {
		t.Fatal(err)
	}
	assertCohortRuns(t, post, newRun.ID)
}
