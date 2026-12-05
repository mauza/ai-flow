package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

// The acceptance scenario uses two distinct graded runs per side. This is not
// the improver's minimum failure count or the number of rubric rows.
const evaluationN = 2
const evaluationTheme = "missing-line-citations"

func TestAutoApplyEvaluation(t *testing.T) {
	for _, target := range []struct{ kind, name string }{
		{TargetPreset, "code-review"},
		{TargetPlanner, "guidance"},
	} {
		t.Run(target.kind, func(t *testing.T) {
			for _, tc := range []struct {
				name, metric  string
				shortBaseline bool
				unknownUsage  bool
				newerEdit     bool
			}{
				{name: "kept"},
				{name: "success_regression", metric: "success"},
				{name: "targeted_cause_regression", metric: evaluationTheme},
				{name: "token_regression", metric: "token"},
				{name: "insufficient_baseline", shortBaseline: true},
				{name: "unknown_token_usage", unknownUsage: true},
				{name: "newer_edit_survives", metric: "token", newerEdit: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := t.Context()
					var draft string
					a := setupImprovementApp(t, func(string) string { return draft })
					setAutoApply(t, a, "auto_apply: true\n")
					if target.kind == TargetPlanner {
						// setupImprovementApp replaces the planner settings, so give the
						// baseline an actual guidance version to pin on its runs.
						if _, err := a.EditConfig(ctx, false, ConfigEdit{Section: "settings", Name: "planner", YAML: "model: gpt-6.1-sol\nstream: false\nguidance: Keep plans focused.\n"}); err != nil {
							t.Fatal(err)
						}
					}
					before, ok := currentTargetText(a.Cfg.Current(), target.kind, target.name)
					if !ok {
						t.Fatal("missing config target")
					}
					p := &store.ImprovementProposal{
						Title: "Require citations", Theme: evaluationTheme,
						Reason: "Improve review guidance.", TargetKind: target.kind, Target: target.name,
						BeforeText: before, AfterText: before + "\nCite the relevant file and line.",
					}
					p.BeforeHash, p.AfterHash = promptHash(p.BeforeText), promptHash(p.AfterText)
					key := TargetKey(target.kind, target.name)
					base := store.Now() - time.Hour.Milliseconds()
					if tc.metric == "token" {
						// Older than the N-run window: including it masks the token regression.
						seedEvaluationRun(t, a, "older-baseline", base-10, base-9,
							evaluationGrade{key, p.BeforeHash, store.RunSucceeded, 100000, false}, true)
					}
					beforeCount := evaluationN
					if tc.shortBaseline {
						beforeCount--
					}
					for i := range beforeCount {
						id := fmt.Sprintf("baseline-%d", i)
						start := base + int64(i)*10
						grade := evaluationGrade{key, p.BeforeHash, store.RunSucceeded, 100, i == 0}
						seedEvaluationRun(t, a, id, start, start+1, grade, true)
						if grade.targetedFailure {
							p.EvidenceRuns = append(p.EvidenceRuns, id)
						}
					}
					reply, err := json.Marshal(improverReply{Action: "propose", Title: p.Title,
						Theme: p.Theme, Reason: p.Reason, RunIDs: p.EvidenceRuns, AfterText: p.AfterText})
					if err != nil {
						t.Fatal(err)
					}
					draft = string(reply)
					// Draft from the one targeted failure, independently of how many
					// comparable runs evaluation requires on either side.
					st, err := a.RunImprover(ctx, ImproverOptions{Trigger: "schedule", MinFailures: 1})
					if err != nil || len(st.AutoApplied) != 1 {
						t.Fatalf("expected one scheduled auto-apply: %+v (err %v)", st, err)
					}
					a.LLM = nil // Settlement and changelog facts must not need a model.
					p.ID = st.AutoApplied[0]
					applied := mustGetAutoApplyProposal(t, a, p.ID)
					if applied.Status != store.ProposalApplied || applied.DecidedBy != "auto" || applied.DecidedAt <= base {
						t.Fatalf("expected a recorded automatic apply, got %+v", applied)
					}
					assertEvaluationText(t, a, p, p.AfterText)
					assertEvaluationEvent(t, evaluationMarkdown(t, a), p.Title, "applied", "")

					// Leave one post-edit slot empty. Each decoy could fill it and
					// cause a false token regression if mistaken for a comparable run.
					at := applied.DecidedAt
					decoy := evaluationGrade{key, p.AfterHash, store.RunSucceeded, 10000, false}
					seedEvaluationRun(t, a, "ungraded", at+1, at+2, decoy, false)
					unrelated := decoy
					unrelated.key = TargetKey(target.kind, "another-target")
					seedEvaluationRun(t, a, "unrelated", at+3, at+4, unrelated, true)
					// The run pinned the old version before the edit but only
					// finished and got its grade after the edit.
					inFlight := decoy
					inFlight.hash = p.BeforeHash
					seedEvaluationRun(t, a, "pre-edit-in-flight", at-1, at+5, inFlight, true)
					post := evaluationGrade{key, p.AfterHash, store.RunSucceeded, 100, false}
					switch tc.metric {
					case "success":
						post.status = store.RunFailed
					case "token":
						post.tokens = 10000
					}
					if tc.unknownUsage {
						post.tokens = 0
					}
					for i := range evaluationN {
						post.targetedFailure = i == 0 || tc.metric == evaluationTheme
						start := at + 10 + int64(i)*10
						if i == evaluationN-1 {
							// Keep fixture completions in the past when reconciling.
							time.Sleep(time.Until(time.UnixMilli(start)))
							a.reconcileLedgers(ctx)
							assertEvaluationUnsettled(t, a, p)
							if !tc.shortBaseline {
								assertComparisonEvaluation(t, a, p.ID, store.ComparisonWaiting, "waiting", 2, 1)
							}
						}
						seedEvaluationRun(t, a, fmt.Sprintf("candidate-%d", i), start, start+1, post, true)
					}

					if tc.name == "kept" {
						// This comparable run is too late for the first N. It
						// would make a larger post-edit window look regressed.
						seedEvaluationRun(t, a, "later-candidate", at+23, at+24, decoy, true)
					}
					time.Sleep(time.Until(time.UnixMilli(at + 26)))
					wantText, event := p.AfterText, "kept"
					if tc.newerEdit {
						// The owner saves a different prompt, then returns to
						// identical text. Equal hashes don't authorize a revert.
						for _, text := range []string{p.AfterText + "\nOwner added a newer rule.", p.AfterText} {
							if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, p, text)); err != nil {
								t.Fatal(err)
							}
						}
					} else if tc.metric != "" {
						wantText, event = p.BeforeText, "reverted"
					}

					a.reconcileLedgers(ctx)
					assertEvaluationText(t, a, p, wantText)
					md := evaluationMarkdown(t, a)
					ledger := a.Engine.Ledger(ctx, "sandbox")
					assertEvaluationEvent(t, md, p.Title, "applied", "")
					switch {
					case tc.shortBaseline:
						assertEvaluationUnsettled(t, a, p)
						assertEvaluationEvent(t, md, p.Title, store.ComparisonInsufficient, "baseline")
					case tc.unknownUsage:
						assertEvaluationUnsettled(t, a, p)
						assertEvaluationEvent(t, md, p.Title, store.ComparisonInsufficient, "missing token usage")
						d := assertComparisonEvaluation(t, a, p.ID, store.ComparisonInsufficient, "missing token usage", 2, 2)
						if d.After.MeanTokens != nil || d.After.TokenRuns != 0 {
							t.Fatalf("unknown tokens counted as observed: %+v", d.After)
						}
					case tc.newerEdit:
						assertEvaluationEvent(t, md, p.Title, store.ComparisonSuperseded, "newer edit")
						for _, state := range []string{"kept", "reverted"} {
							if evaluationEventCount(md, p.Title, state, "") != 0 {
								t.Errorf("superseded edit was reported as %s:\n%s", state, md)
							}
						}
					default:
						assertEvaluationEvent(t, md, p.Title, event, tc.metric)
						d := assertComparisonEvaluation(t, a, p.ID, event, tc.metric, 2, 2)
						if d.Before.SuccessRate == nil || *d.Before.SuccessRate != 1 ||
							d.Before.TargetedRate == nil || *d.Before.TargetedRate != .5 ||
							d.Before.MeanTokens == nil || *d.Before.MeanTokens != 100 {
							t.Fatalf("incorrect baseline metrics: %+v", d.Before)
						}
						assertCohortRuns(t, d.Candidates, "candidate-0", "candidate-1")
						if event == "reverted" {
							found := false
							for _, item := range ledger {
								if item.Title == p.Title && item.Status == engine.LedgerReverted &&
									strings.Contains(strings.ToLower(item.Summary+" "+item.Evidence), tc.metric) {
									found = true
								}
							}
							if !found {
								t.Errorf("ledger lacks reverted entry with %q regression reason: %+v", tc.metric, ledger)
							}
						}
					}

					revisions, err := a.Store.ListPromptRevisions(ctx, p.TargetKind, p.Target, 100)
					if err != nil {
						t.Fatal(err)
					}
					a.reconcileLedgers(ctx)
					assertEvaluationText(t, a, p, wantText)
					if got := evaluationMarkdown(t, a); got != md {
						t.Errorf("reconciliation changed changelog on replay:\n%s\nwant:\n%s", got, md)
					}
					if got := a.Engine.Ledger(ctx, "sandbox"); !reflect.DeepEqual(got, ledger) {
						t.Errorf("reconciliation changed ledger on replay: %+v, want %+v", got, ledger)
					}
					if got, err := a.Store.ListPromptRevisions(ctx, p.TargetKind, p.Target, 100); err != nil || !reflect.DeepEqual(got, revisions) {
						t.Errorf("reconciliation changed prompt revisions on replay: %v (err %v), want %v", got, err, revisions)
					}
				})
			}
		})
	}
}

func TestAutoApplyEvaluationRecovery(t *testing.T) {
	ctx := t.Context()
	path := autoApplyLedgerDB(t, `CREATE TRIGGER fail_settlement BEFORE INSERT ON kv
		WHEN NEW.key = 'improvement/ledger-pending/ledger-test/reverted' AND EXISTS (SELECT 1 FROM kv WHERE key = 'test/fail-settlement')
		BEGIN SELECT RAISE(ABORT, 'injected settlement failure'); END;
		CREATE TRIGGER fail_revert_ack BEFORE DELETE ON kv
		WHEN OLD.key = 'improvement/ledger-pending/ledger-test/reverted' AND EXISTS (SELECT 1 FROM kv WHERE key = 'test/fail-ack')
		BEGIN SELECT RAISE(ABORT, 'injected acknowledgment failure'); END`)
	open := func() *App {
		a := setupImprovementAppAt(t, func(string) string { return "" }, path)
		a.LLM = nil
		return a
	}
	a := open()
	setAutoApply(t, a, "auto_apply: true\n")
	p := seedLedgerProposal(t, a)
	exactBefore := p.BeforeText + "\n\n"
	if _, err := a.EditConfig(ctx, false, configEditForCohort(t, a, p, exactBefore)); err != nil {
		t.Fatal(err)
	}
	base := store.Now() - 1000
	g := evaluationGrade{TargetKey(p.TargetKind, p.Target), p.BeforeHash, store.RunSucceeded, 100, false}
	for i := range evaluationN {
		seedEvaluationRun(t, a, fmt.Sprintf("before-%d", i), base, base+1, g, true)
	}
	if !a.autoApplyProposal(ctx, p) {
		t.Fatal("auto-apply failed")
	}
	at := mustGetAutoApplyProposal(t, a, p.ID).DecidedAt
	g.hash, g.tokens = p.AfterHash, 200
	for i := range evaluationN {
		seedEvaluationRun(t, a, fmt.Sprintf("after-%d", i), at+1, at+2, g, true)
	}
	time.Sleep(time.Until(time.UnixMilli(at + 4)))
	if err := a.Store.WriteKV(ctx, map[string]string{"test/fail-settlement": "1", "test/fail-ack": "1"}, nil); err != nil {
		t.Fatal(err)
	}
	a.reconcileLedgers(ctx)
	assertEvaluationUnsettled(t, a, p)
	if c, err := a.Store.GetImprovementComparison(ctx, p.ID); err != nil || c.Evaluation != nil {
		t.Fatalf("failed settlement left a decision: %+v (%v)", c, err)
	}
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	a = open()
	assertEvaluationText(t, a, p, p.AfterText)
	if err := a.Store.WriteKV(ctx, nil, []string{"test/fail-settlement"}); err != nil {
		t.Fatal(err)
	}
	a.reconcileLedgers(ctx)
	assertEvaluationText(t, a, p, p.BeforeText)
	d := assertComparisonEvaluation(t, a, p.ID, store.ComparisonReverted, "tokens", 2, 2)
	if d.After.MeanTokens == nil || *d.After.MeanTokens != 200 {
		t.Fatalf("incorrect post-edit token mean: %+v", d.After)
	}
	md, ledger := evaluationMarkdown(t, a), a.Engine.Ledger(ctx, "sandbox")
	assertEvaluationEvent(t, md, p.Title, "reverted", "100.00 -> 200.00")
	pending := kvProposalLedgerPending + p.ID + "/reverted"
	if _, err := a.Store.GetKV(ctx, pending); err != nil {
		t.Fatalf("failed acknowledgment lost outbox intent: %v", err)
	}
	if err := a.Store.Close(); err != nil {
		t.Fatal(err)
	}
	a = open()
	if err := a.Store.WriteKV(ctx, nil, []string{"test/fail-ack"}); err != nil {
		t.Fatal(err)
	}
	a.reconcileLedgers(ctx)
	assertEvaluationText(t, a, p, p.BeforeText)
	if got := a.Cfg.Current().Catalog.Presets[p.Target].Prompt; got != exactBefore {
		t.Fatalf("restore lost the exact prior field value: got %q, want %q", got, exactBefore)
	}
	if got := assertComparisonEvaluation(t, a, p.ID, store.ComparisonReverted, "tokens", 2, 2); !reflect.DeepEqual(got, d) {
		t.Fatalf("restart changed decision: %+v, want %+v", got, d)
	}
	if _, err := a.Store.GetKV(ctx, pending); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("replay did not acknowledge delivery: %v", err)
	}
	if got := a.Engine.Ledger(ctx, "sandbox"); !reflect.DeepEqual(got, ledger) {
		t.Fatalf("replay changed ledger: %+v, want %+v", got, ledger)
	}
	if got := evaluationMarkdown(t, a); got != md {
		t.Fatalf("replay changed changelog:\n%s\nwant:\n%s", got, md)
	}
}

func assertComparisonEvaluation(t *testing.T, a *App, id, state, reason string, before, after int) *store.ComparisonEvaluation {
	t.Helper()
	c, err := a.Store.GetImprovementComparison(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	d := c.Evaluation
	if d == nil || d.State != state || !strings.Contains(d.Reason, reason) || d.Before.Runs != before || d.After.Runs != after {
		t.Fatalf("unexpected persisted evaluation: %+v", d)
	}
	return d
}

type evaluationGrade struct {
	key, hash, status string
	tokens            int64
	targetedFailure   bool
}

// Persist what execution and grading would have recorded, without running a
// pod or grading model. The supplied timestamps are independent of wall time.
func seedEvaluationRun(t *testing.T, a *App, id string, start, finish int64, g evaluationGrade, graded bool, legacy ...bool) {
	t.Helper()
	ctx := t.Context()
	const project, flowName = "sandbox", "review-work"
	r := &store.Run{ID: id, Project: project, FlowName: flowName, FlowVersion: 1,
		Status: g.status, StartedAt: start, FinishedAt: finish, Tokens: g.tokens}
	if err := a.Store.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.UpdateRun(ctx, id, map[string]any{"created_at": start}); err != nil {
		t.Fatal(err)
	}
	versions := map[string]string{g.key: g.hash}
	var exposures map[string]store.PromptExposure
	if len(legacy) == 0 {
		exposures = map[string]store.PromptExposure{g.key: {VersionHash: g.hash, AdmittedAt: start}}
	}
	if err := a.Store.UpsertRunFacts(ctx, &store.RunFacts{RunID: id, Project: project, FlowName: flowName, FlowVersion: 1,
		Status: g.status, CreatedAt: start, FinishedAt: finish, WallMs: finish - start, Tokens: g.tokens, PromptVersions: versions}, exposures); err != nil {
		t.Fatal(err)
	}
	if !graded {
		return
	}
	grade := &store.RunGrade{ID: id + "-grade", RunID: id, Project: project, FlowName: flowName,
		Rubric: "instruction_adherence", RubricVersion: "v", Pass: !g.targetedFailure, PromptVersions: versions, CreatedAt: finish + 1}
	if g.targetedFailure {
		grade.TargetKind, grade.Target, _ = strings.Cut(g.key, ":")
		grade.Blame, grade.Theme = store.BlameAgent, evaluationTheme
		grade.Reason = "The review did not cite file lines."
	} else {
		grade.Reason = "The review cited file lines."
	}
	if err := a.Store.UpsertRunGrades(ctx, []*store.RunGrade{grade}); err != nil {
		t.Fatal(err)
	}
}

func assertEvaluationText(t *testing.T, a *App, p *store.ImprovementProposal, want string) {
	t.Helper()
	if got, ok := currentTargetText(a.Cfg.Current(), p.TargetKind, p.Target); !ok || got != strings.TrimSpace(want) {
		t.Errorf("live %s:%s hash = %s, want %s", p.TargetKind, p.Target, promptHash(got), promptHash(want))
	}
}

func evaluationMarkdown(t *testing.T, a *App) string {
	t.Helper()
	now := time.Now().Add(time.Hour)
	e, err := a.buildChangelogEntry(t.Context(), "sandbox", config.ProjectChangelog{}, 0, now.UnixMilli(), now)
	if err != nil {
		t.Fatal(err)
	}
	return e.Markdown
}

func evaluationEventCount(md, title, state, reason string) int {
	n := 0
	for line := range strings.SplitSeq(strings.ToLower(md), "\n") {
		if strings.Contains(line, strings.ToLower(title)) && strings.Contains(line, state) && strings.Contains(line, reason) {
			n++
		}
	}
	return n
}

func assertEvaluationEvent(t *testing.T, md, title, state, reason string) {
	t.Helper()
	if got := evaluationEventCount(md, title, state, ""); got != 1 {
		t.Errorf("changelog has %d %s entries for %q, want 1:\n%s", got, state, title, md)
	} else if reason != "" && evaluationEventCount(md, title, state, reason) != 1 {
		t.Errorf("changelog %s entry for %q lacks the %q regression reason:\n%s", state, title, reason, md)
	}
}

func assertEvaluationUnsettled(t *testing.T, a *App, p *store.ImprovementProposal) {
	t.Helper()
	assertEvaluationText(t, a, p, p.AfterText)
	md := evaluationMarkdown(t, a)
	for _, state := range []string{"kept", "reverted"} {
		if evaluationEventCount(md, p.Title, state, "") != 0 {
			t.Errorf("insufficient evidence: candidate reported as %s:\n%s", state, md)
		}
	}
	for _, item := range a.Engine.Ledger(t.Context(), "sandbox") {
		if item.Title == p.Title && item.Status == engine.LedgerReverted {
			t.Errorf("insufficient evidence: candidate reverted in ledger: %+v", item)
		}
	}
}
