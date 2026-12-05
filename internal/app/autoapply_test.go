package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

func setAutoApply(t *testing.T, a *App, extra string) {
	t.Helper()
	y := "auto_grade: true\nmodel: gpt-6.1-sol\nimprover_model: gpt-6.1-sol\nmin_failures: 2\n" + extra
	if _, err := a.EditConfig(context.Background(), true, ConfigEdit{Section: "settings", Name: "improvement", YAML: y}); err != nil {
		t.Fatal(err)
	}
}

// draftApp drafts one preset proposal for two failing runs of sandbox.
func draftApp(t *testing.T) (*App, string) {
	t.Helper()
	return draftAppWithBarrier(t, func() {})
}

func draftAppWithBarrier(t *testing.T, beforeReply func()) (*App, string) {
	t.Helper()
	var origPrompt string
	a := setupImprovementApp(t, func(body string) string {
		beforeReply()
		out, _ := json.Marshal(map[string]any{
			"action": "propose", "theme": "token-budget", "title": "Budget tokens", "reason": "Runs overspent.",
			"run_ids":    regexp.MustCompile(`r-[0-9a-z-]+`).FindAllString(body, -1),
			"after_text": origPrompt + "\nStay within the token budget.",
		})
		return string(out)
	})
	origPrompt = strings.TrimSpace(a.Cfg.Current().Catalog.Presets["code-review"].Prompt)
	failGrade(t, a, 1, "token-budget-overrun")
	failGrade(t, a, 2, "excessive-token-use")
	return a, origPrompt
}

func TestAutoApplyIsOffByDefault(t *testing.T) {
	a, orig := draftApp(t)
	st, err := a.RunImprover(context.Background(), ImproverOptions{Trigger: "schedule"})
	if err != nil || st.ProposalsCreated != 1 || len(st.AutoApplied) != 0 {
		t.Fatalf("%v %+v", err, st)
	}
	p, _ := a.Store.GetProposal(context.Background(), st.ProposalIDs[0])
	if p.Status != store.ProposalPending || strings.TrimSpace(a.Cfg.Current().Catalog.Presets["code-review"].Prompt) != orig {
		t.Fatalf("applied without being asked: %+v", p)
	}
}

func TestAutoApplyAppliesAndRecordsInTheLedger(t *testing.T) {
	a, orig := draftApp(t)
	ctx := context.Background()
	setAutoApply(t, a, "auto_apply: true\n")
	st, err := a.RunImprover(ctx, ImproverOptions{Trigger: "schedule"})
	if err != nil || len(st.AutoApplied) != 1 || st.AutoApplied[0] != st.ProposalIDs[0] {
		t.Fatalf("%v %+v", err, st)
	}
	p, _ := a.Store.GetProposal(ctx, st.ProposalIDs[0])
	if p.Status != store.ProposalApplied || p.DecidedBy != "auto" || !strings.Contains(p.DecisionNote, "automatically") {
		t.Fatalf("%+v", p)
	}
	if got := a.Cfg.Current().Catalog.Presets["code-review"].Prompt; !strings.Contains(got, "Stay within the token budget.") {
		t.Fatalf("prompt not changed: %q", got)
	}
	var found *engine.LedgerEntry
	for _, it := range a.Engine.Ledger(ctx, "sandbox") {
		if it.Key == "auto-proposal-"+p.ID {
			found = &it
		}
	}
	if found == nil || found.Status != engine.LedgerShipped || !strings.Contains(found.Evidence, promptHash(orig)) || !strings.Contains(found.Evidence, p.AfterHash) || !strings.Contains(found.Evidence, p.ID) {
		t.Fatalf("ledger entry: %+v", found)
	}
}

func TestAutoApplyHonorsTheDailyCapAndLeavesConflictsPending(t *testing.T) {
	a, _ := draftApp(t)
	ctx := context.Background()
	setAutoApply(t, a, "auto_apply: true\nauto_apply_max_per_day: 1\n")
	cfg := a.Cfg.Current()
	preset := strings.TrimSpace(cfg.Catalog.Presets["code-review"].Prompt)
	guidance := strings.TrimSpace(cfg.Catalog.Planner.Guidance)
	mk := func(id, kind, target, before string) *store.ImprovementProposal {
		p := &store.ImprovementProposal{ID: id, TargetKind: kind, Target: target, Title: id, Reason: "r", BeforeText: before, BeforeHash: promptHash(before), AfterText: before + "\nmore " + id, AfterHash: promptHash(before + "\nmore " + id)}
		if err := a.Store.CreateProposal(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	status := func(id string) string {
		p, err := a.Store.GetProposal(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return p.Status
	}

	stale := mk("stale", TargetPreset, "code-review", "an older text nobody has now")
	if a.autoApplyProposal(ctx, stale) || status("stale") != store.ProposalPending {
		t.Fatal("a conflicting proposal must stay pending")
	}
	if len(a.Engine.Ledger(ctx, "sandbox")) != 0 {
		t.Fatal("a pending proposal reached the ledger")
	}

	first, second := mk("first", TargetPreset, "code-review", preset), mk("second", TargetPlanner, "guidance", guidance)
	if !a.autoApplyProposal(ctx, first) || status("first") != store.ProposalApplied {
		t.Fatal("the first apply of the day must go through")
	}
	if a.autoApplyProposal(ctx, second) || status("second") != store.ProposalPending {
		t.Fatal("the daily cap was ignored")
	}
}
