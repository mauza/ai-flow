package app

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/store"
	"sigs.k8s.io/yaml"
)

func autoApplyBarrier() (pause func(), entered <-chan struct{}, release func()) {
	arrived, resume := make(chan struct{}), make(chan struct{})
	return sync.OnceFunc(func() {
		close(arrived)
		<-resume
	}), arrived, sync.OnceFunc(func() { close(resume) })
}

func draftAcrossSettingsSave(t *testing.T, a *App, entered <-chan struct{}, release func(), save func()) *store.ImprovementProposal {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var result *ImproverRunStatus
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, err = a.RunImprover(ctx, ImproverOptions{Trigger: "schedule"})
	}()
	defer func() {
		release()
		cancel()
		<-done
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatalf("improver finished before the barrier: result=%+v err=%v", result, err)
	case <-ctx.Done():
		t.Fatalf("improver did not reach the barrier: %v", ctx.Err())
	}
	save()
	release()
	<-done
	if err != nil || result == nil || len(result.ProposalIDs) != 1 {
		t.Fatalf("want one drafted proposal: result=%+v err=%v", result, err)
	}
	return mustGetAutoApplyProposal(t, a, result.ProposalIDs[0])
}

func mustGetAutoApplyProposal(t *testing.T, a *App, id string) *store.ImprovementProposal {
	t.Helper()
	p, err := a.Store.GetProposal(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAutoApplyRespectsConcurrentSettingsSave(t *testing.T) {
	for _, tc := range []struct {
		name         string
		duringDraft  bool
		changePrompt bool
	}{
		{name: "sibling_during_draft", duringDraft: true},
		{name: "target_during_draft", duringDraft: true, changePrompt: true},
		{name: "sibling_before_config_lock"},
		{name: "target_before_config_lock", changePrompt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pause, entered, release := autoApplyBarrier()
			var a *App
			var orig string
			if tc.duringDraft {
				a, orig = draftAppWithBarrier(t, pause)
			} else {
				a, orig = draftApp(t)
				a.beforeApplyConfigLock = pause
			}
			setAutoApply(t, a, "auto_apply: true\n")

			const description = "Owner saved a new description."
			ownerPrompt := orig
			if tc.changePrompt {
				ownerPrompt += "\nOwner edited the prompt."
			}
			p := draftAcrossSettingsSave(t, a, entered, release, func() {
				edit, err := buildTargetConfigEdit(a.Cfg.Current(), TargetPreset, "code-review", ownerPrompt)
				if err != nil {
					t.Fatal(err)
				}
				var entry map[string]any
				if err := yaml.Unmarshal([]byte(edit.YAML), &entry); err != nil {
					t.Fatal(err)
				}
				entry["description"] = description
				b, err := yaml.Marshal(entry)
				if err != nil {
					t.Fatal(err)
				}
				edit.YAML = string(b)
				if _, err := a.EditConfig(t.Context(), false, edit); err != nil {
					t.Fatal(err)
				}
			})
			if p.BeforeHash != promptHash(orig) || p.AfterHash == p.BeforeHash {
				t.Fatalf("expected a change drafted against the original prompt: before=%s after=%s", p.BeforeHash, p.AfterHash)
			}
			wantStatus, wantPrompt := store.ProposalApplied, p.AfterText
			if tc.changePrompt {
				wantStatus, wantPrompt = store.ProposalPending, ownerPrompt
			}
			preset := a.Cfg.Current().Catalog.Presets["code-review"]
			if p.Status != wantStatus {
				t.Errorf("proposal status = %s, want %s", p.Status, wantStatus)
			}
			if got := promptHash(preset.Prompt); got != promptHash(wantPrompt) {
				t.Errorf("live prompt hash = %s, want %s", got, promptHash(wantPrompt))
			}
			if preset.Description != description {
				t.Errorf("UI description save was overwritten: got %q, want %q", preset.Description, description)
			}
		})
	}
}

func TestAutoApplyRespectsDisableDuringDraft(t *testing.T) {
	pause, entered, release := autoApplyBarrier()
	a, orig := draftAppWithBarrier(t, pause)
	setAutoApply(t, a, "auto_apply: true\n")
	p := draftAcrossSettingsSave(t, a, entered, release, func() { setAutoApply(t, a, "auto_apply: false\n") })
	if p.Status != store.ProposalPending {
		t.Errorf("disabled during drafting: proposal status = %s, want pending", p.Status)
	}
	if got := promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt); got != promptHash(orig) {
		t.Error("disabled during drafting: automatic apply changed the live prompt")
	}
}

func seedAutoApplyCandidate(t *testing.T, a *App, id string) *store.ImprovementProposal {
	t.Helper()
	before := strings.TrimSpace(a.Cfg.Current().Catalog.Presets["code-review"].Prompt)
	after := before + "\nStay within the token budget."
	p := &store.ImprovementProposal{
		ID: id, Title: id, TargetKind: TargetPreset, Target: "code-review",
		BeforeText: before, BeforeHash: promptHash(before), AfterText: after, AfterHash: promptHash(after),
	}
	if err := a.Store.CreateProposal(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAutoApplyCountsRecentDecisionOnOldProposal(t *testing.T) {
	for _, tc := range []struct {
		name      string
		age       time.Duration
		wantApply bool
	}{
		{name: "recent", age: time.Hour},
		{name: "at_cutoff", age: 24 * time.Hour, wantApply: true},
		{name: "one_ms_inside", age: 24*time.Hour - time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupImprovementApp(t, func(string) string { return "" })
			setAutoApply(t, a, "auto_apply: true\nauto_apply_max_per_day: 1\n")
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				now := store.Now() // synctest freezes the clock throughout these synchronous DB calls.
				old := &store.ImprovementProposal{
					ID: tc.name + "-old-auto", Status: store.ProposalApplied, DecidedBy: "auto",
					CreatedAt: now - (48 * time.Hour).Milliseconds(), DecidedAt: now - tc.age.Milliseconds(),
				}
				if err := a.Store.CreateProposal(ctx, old); err != nil {
					t.Fatal(err)
				}
				for i := range 200 {
					p := &store.ImprovementProposal{
						ID: fmt.Sprintf("%s-manual-%d", tc.name, i), Status: store.ProposalApplied, DecidedBy: "ui",
						CreatedAt: old.CreatedAt + int64(i) + 1, DecidedAt: now,
					}
					if err := a.Store.CreateProposal(ctx, p); err != nil {
						t.Fatal(err)
					}
				}
				p := seedAutoApplyCandidate(t, a, tc.name+"-candidate")
				got := a.autoApplyProposal(ctx, p)
				wantStatus, wantHash := store.ProposalPending, p.BeforeHash
				if tc.wantApply {
					wantStatus, wantHash = store.ProposalApplied, p.AfterHash
				}
				if status := mustGetAutoApplyProposal(t, a, p.ID).Status; got != tc.wantApply || status != wantStatus {
					t.Errorf("after an auto decision %s ago on an older proposal: applied=%t status=%s, want applied=%t status=%s", tc.age, got, status, tc.wantApply, wantStatus)
				}
				if promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt) != wantHash {
					t.Error("live prompt did not respect the decision-time cap")
				}
			})
		})
	}
}

func TestAutoApplyDecisionWriteFailureDoesNotChangeConfig(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, triggerErr := db.ExecContext(ctx, `CREATE TRIGGER fail_auto_decision BEFORE UPDATE OF status ON improvement_proposals
		WHEN OLD.id = 'late-failure' AND NEW.status = 'applied' AND NEW.decided_by = 'auto'
		BEGIN SELECT RAISE(ABORT, 'injected automatic decision write failure'); END`)
	closeErr := db.Close() // Release the file before the app opens it in exclusive mode.
	if triggerErr != nil || closeErr != nil {
		t.Fatalf("install decision failure trigger: %v; close DB: %v", triggerErr, closeErr)
	}

	a := setupImprovementAppAt(t, func(string) string { return "" }, path)
	setAutoApply(t, a, "auto_apply: true\n")
	p := seedAutoApplyCandidate(t, a, "late-failure")
	before, err := a.Store.GetKV(ctx, kvCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if a.autoApplyProposal(ctx, p) {
		t.Error("reported a successful application despite a failed decision write")
	}
	if row := mustGetAutoApplyProposal(t, a, p.ID); row.Status != store.ProposalPending || row.DecidedAt != 0 {
		t.Errorf("failed decision write left status=%s decided_at=%d, want pending and undecided", row.Status, row.DecidedAt)
	}
	if got := promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt); got != p.BeforeHash {
		t.Error("failed decision write changed the live prompt")
	}
	after, err := a.Store.GetKV(ctx, kvCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Error("failed decision write changed the persisted catalog")
	}
}
