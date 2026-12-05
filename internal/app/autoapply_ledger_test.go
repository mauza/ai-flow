package app

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

func autoApplyLedgerDB(t *testing.T, trigger string) string {
	t.Helper()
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
	_, triggerErr := db.ExecContext(t.Context(), trigger)
	if closeErr := db.Close(); triggerErr != nil || closeErr != nil {
		t.Fatalf("install failure trigger: %v; close DB: %v", triggerErr, closeErr)
	}
	return path
}

func seedLedgerProposal(t *testing.T, a *App) *store.ImprovementProposal {
	t.Helper()
	run := seedFinishedRun(t, a, "ledger-evidence", store.RunFailed)
	before := strings.TrimSpace(a.Cfg.Current().Catalog.Presets["code-review"].Prompt)
	after := before + "\nStay within the token budget."
	p := &store.ImprovementProposal{
		ID: "ledger-test", Title: "Budget tokens", TargetKind: TargetPreset, Target: "code-review",
		BeforeText: before, BeforeHash: promptHash(before), AfterText: after, AfterHash: promptHash(after),
		EvidenceRuns: []string{run.ID},
	}
	if err := a.Store.CreateProposal(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAutoApplyLedgerIntentFailureRollsBack(t *testing.T) {
	ctx := t.Context()
	path := autoApplyLedgerDB(t, `CREATE TRIGGER fail_intent BEFORE INSERT ON kv
		WHEN NEW.key = 'improvement/ledger-pending/ledger-test'
		BEGIN SELECT RAISE(ABORT, 'injected ledger intent failure'); END`)
	a := setupImprovementAppAt(t, func(string) string { return "" }, path)
	setAutoApply(t, a, "auto_apply: true\n")
	p := seedLedgerProposal(t, a)
	before, err := a.Store.GetKV(ctx, kvCatalog)
	if err != nil {
		t.Fatal(err)
	}
	if a.autoApplyProposal(ctx, p) {
		t.Fatal("apply succeeded despite failure to write its intent")
	}
	if row := mustGetAutoApplyProposal(t, a, p.ID); row.Status != store.ProposalPending || row.DecidedAt != 0 {
		t.Fatalf("decision did not roll back: %+v", row)
	}
	if after, err := a.Store.GetKV(ctx, kvCatalog); err != nil || after != before {
		t.Fatalf("persisted catalog changed: %v", err)
	}
	if got := promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt); got != p.BeforeHash {
		t.Fatal("live prompt changed after rollback")
	}
	if _, err := a.Store.GetKV(ctx, kvImpApplied+"presets/code-review"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("protection marker survived rollback: %v", err)
	}
	if _, err := a.Store.GetKV(ctx, kvProposalLedgerPending+p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("intent survived rollback: %v", err)
	}
	if entries := a.Engine.Ledger(ctx, "sandbox"); len(entries) != 0 {
		t.Fatalf("ledger changed after rollback: %+v", entries)
	}
}

func TestAutoApplyLedgerRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
		written bool
	}{
		{"delivery_failed", `CREATE TRIGGER fail_delivery BEFORE INSERT ON kv
			WHEN NEW.key = 'knowledge/sandbox/ledger' AND EXISTS (SELECT 1 FROM kv WHERE key = 'test/blocked')
			BEGIN SELECT RAISE(ABORT, 'injected ledger delivery failure'); END`, false},
		{"delivered_before_ack", `CREATE TRIGGER fail_ack BEFORE DELETE ON kv
			WHEN OLD.key = 'improvement/ledger-pending/ledger-test' AND EXISTS (SELECT 1 FROM kv WHERE key = 'test/blocked')
			BEGIN SELECT RAISE(ABORT, 'injected ledger acknowledgment failure'); END`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := autoApplyLedgerDB(t, tc.trigger)
			a := setupImprovementAppAt(t, func(string) string { return "" }, path)
			setAutoApply(t, a, "auto_apply: true\n")
			p := seedLedgerProposal(t, a)
			pending := "improvement/ledger-pending/" + p.ID
			if err := a.Store.SetKV(ctx, "test/blocked", "yes"); err != nil {
				t.Fatal(err)
			}
			if !a.autoApplyProposal(ctx, p) {
				t.Fatal("delivery failure prevented a committed apply")
			}
			if _, err := a.Store.GetKV(ctx, pending); err != nil {
				t.Fatalf("intent not retained: %v", err)
			}
			entries := a.Engine.Ledger(ctx, "sandbox")
			wantCount := 0
			if tc.written {
				wantCount = 1
			}
			if len(entries) != wantCount {
				t.Fatalf("unexpected ledger before retry: %+v", entries)
			}
			var edited engine.LedgerEntry
			if tc.written {
				// Replay must not overwrite a later edit, even if the delivery
				// was never acknowledged by the original process.
				edited = entries[0]
				edited.Status = engine.LedgerReverted
				if err := a.Engine.UpsertLedger(ctx, "sandbox", edited); err != nil {
					t.Fatal(err)
				}
			}
			decision := mustGetAutoApplyProposal(t, a, p.ID)
			if err := a.Store.Close(); err != nil {
				t.Fatal(err)
			}
			a = setupImprovementAppAt(t, func(string) string { return "" }, path)
			if got := promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt); got != p.AfterHash {
				t.Fatal("restart lost the applied prompt")
			}
			setAutoApply(t, a, "auto_apply: false\n") // Delivery is independent of apply policy.
			ownerPrompt := p.AfterText + "\nKeep this later owner edit."
			edit, err := buildTargetConfigEdit(a.Cfg.Current(), p.TargetKind, p.Target, ownerPrompt)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.EditConfig(ctx, false, edit); err != nil {
				t.Fatal(err)
			}
			if err := a.Store.WriteKV(ctx, nil, []string{"test/blocked"}); err != nil {
				t.Fatal(err)
			}
			before, err := a.Store.GetKV(ctx, kvCatalog)
			if err != nil {
				t.Fatal(err)
			}
			retryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			done := make(chan struct{})
			go func() {
				defer close(done)
				a.RunScheduleLoop(retryCtx)
			}()
			defer func() { cancel(); <-done }()
			for {
				if _, err := a.Store.GetKV(retryCtx, pending); errors.Is(err, store.ErrNotFound) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				select {
				case <-retryCtx.Done():
					t.Fatal("startup did not acknowledge pending ledger delivery")
				case <-time.After(10 * time.Millisecond):
				}
			}
			wantStatus := engine.LedgerShipped
			if tc.written {
				wantStatus = engine.LedgerReverted
			}
			entries = a.Engine.Ledger(ctx, "sandbox")
			if len(entries) != 1 || entries[0].Key != "auto-proposal-"+p.ID || entries[0].Status != wantStatus {
				t.Fatalf("unexpected ledger after restart: %+v", entries)
			}
			if tc.written && entries[0] != edited {
				t.Fatalf("replay overwrote the delivered entry: %+v", entries[0])
			}
			if after, err := a.Store.GetKV(ctx, kvCatalog); err != nil || after != before {
				t.Fatalf("retry changed persisted config: %v", err)
			}
			if got := promptHash(a.Cfg.Current().Catalog.Presets["code-review"].Prompt); got != promptHash(ownerPrompt) {
				t.Fatal("retry overwrote the owner's prompt")
			}
			if row := mustGetAutoApplyProposal(t, a, p.ID); row.Status != store.ProposalApplied || row.DecidedAt != decision.DecidedAt {
				t.Fatalf("retry changed the decision: %+v", row)
			}
		})
	}
}
