package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// An applied improvement keeps the fields it set and nothing else: every other
// change to the same entry in the config files goes live.
func TestAppliedImprovementsProtectOnlyTheirFields(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile("../../examples/templates/config/fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	path := filepath.Join(t.TempDir(), "config.yaml")
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &App{Store: st, Hub: hub.New()}
	var report *StoredConfig
	restart := func() {
		t.Helper()
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
		files, err := config.Load(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if a.Cfg, report, err = LoadStoredConfig(ctx, st, files); err != nil {
			t.Fatal(err)
		}
		if report.Error != "" {
			t.Fatal(report.Error)
		}
	}
	edit := func(from, to string) {
		t.Helper()
		if strings.Count(src, from) != 1 {
			t.Fatalf("%d of %q in the fixture", strings.Count(src, from), from)
		}
		src = strings.Replace(src, from, to, 1)
		restart()
	}
	apply := func(id, kind, target, after string) {
		t.Helper()
		before, _ := currentTargetText(a.Cfg.Current(), kind, target)
		p := &store.ImprovementProposal{ID: id, Status: store.ProposalPending, TargetKind: kind, Target: target, Title: id,
			BeforeText: before, AfterText: after, BeforeHash: promptHash(before), AfterHash: promptHash(after)}
		if err := st.CreateProposal(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.ApplyProposal(ctx, id, "me", "", "", false); err != nil {
			t.Fatal(err)
		}
	}
	project := func() *config.Project { return a.Cfg.Current().Projects["template-project"] }
	restart()
	apply("p1", TargetProjectAgent, "template-project", "Be brief.")
	apply("p2", TargetPlanner, "guidance", "Plan small.")
	apply("p3", TargetHarness, "pi", "Keep the active snapshot.\nPreserve indentation.")

	// The snapshot hashes raw harness instructions. Matching file text should
	// retire the marker without changing those bytes now or on a sibling edit.
	edit("  pi: { description: Replace runtime with an image containing the pi harness. }\n",
		"  pi:\n    description: Existing harness.\n    instructions: |\n      Keep the active snapshot.\n      Preserve indentation.\n")
	if _, err := st.GetKV(ctx, kvImpApplied+"harnesses/pi"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("harness marker should be retired: %v", err)
	}
	edit("description: Existing harness.", "description: Renamed harness.")
	if h := a.Cfg.Catalog.Harnesses["pi"]; h.Instructions != "Keep the active snapshot.\nPreserve indentation." || h.Description != "Renamed harness." {
		t.Fatalf("harness instructions changed on a description update: %+v", h)
	}

	// Unrelated fields of the same entries still follow the files.
	edit("  start: manual\n", "  start: manual\n  schedules: [{ name: s, every: 1h, enabled: false, task: { title: T } }]\n")
	if len(project().Spec.Schedules) != 1 || project().Spec.Agent.Instructions != "Be brief." {
		t.Fatalf("project: %+v", project().Spec)
	}
	edit("planner:\n  model: gpt-6.1-sol\n", "planner:\n  model: gpt-6-luna\n")
	if p := a.Cfg.Current().Catalog.Planner; p.Model != "gpt-6-luna" || p.Guidance != "Plan small." {
		t.Fatalf("planner: %+v", p)
	}
	if a.FilesError(ctx) != "" || len(report.Protected) != 0 {
		t.Fatalf("no conflict yet: %q %v", a.FilesError(ctx), report.Protected)
	}

	// The files change the protected field: the applied value stands, visibly,
	// also after further restarts.
	edit("  start: manual\n", "  start: manual\n  agent: { instructions: Be thorough. }\n")
	restart()
	if project().Spec.Agent.Instructions != "Be brief." || !strings.Contains(a.FilesError(ctx), "projects/template-project") {
		t.Fatalf("conflict: %q, error %q", project().Spec.Agent.Instructions, a.FilesError(ctx))
	}

	// Putting the applied value in the files settles it; they lead again.
	edit("Be thorough.", "Be brief.")
	if a.FilesError(ctx) != "" {
		t.Fatalf("still reported: %q", a.FilesError(ctx))
	}
	edit("Be brief.", "Be careful.")
	if got := project().Spec.Agent.Instructions; got != "Be careful." {
		t.Fatalf("files no longer lead: %q", got)
	}
}

// A restart must settle an old false conflict even when the on-disk version
// was already recorded as the previous file baseline.
func TestAppliedPlannerGuidanceCatchesUpAcrossRestarts(t *testing.T) {
	ctx := t.Context()
	raw, err := os.ReadFile("../../examples/templates/config/fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	st, err := store.Open(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &App{Store: st, Hub: hub.New()}
	fixture := string(raw)
	const model = "  model: gpt-6.1-sol\n"
	const planner = "planner:\n" + model
	const marker = kvImpApplied + "settings/planner"
	const text = "First line.\n  Preserve internal indentation."
	restart := func(catalog string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(catalog), 0o644); err != nil {
			t.Fatal(err)
		}
		files, err := config.Load(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		var report *StoredConfig
		a.Cfg, report, err = LoadStoredConfig(ctx, st, files)
		if err != nil || report.Error != "" {
			t.Fatalf("restart: %v (%+v)", err, report)
		}
	}
	restart(fixture)
	before, _ := currentTargetText(a.Cfg, TargetPlanner, "guidance")
	p := &store.ImprovementProposal{
		ID: "newline", Status: store.ProposalPending, TargetKind: TargetPlanner, Target: "guidance", Title: "Guidance",
		BeforeText: before, AfterText: text, BeforeHash: promptHash(before), AfterHash: promptHash(text),
	}
	if err := st.CreateProposal(ctx, p); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.ApplyProposal(ctx, p.ID, "me", "", "", false); err != nil {
		t.Fatal(err)
	}
	material := strings.Replace(fixture, planner, planner+"  guidance: |\n    First line.\n     Preserve internal indentation.\n", 1)
	restart(material)
	if !strings.Contains(a.FilesError(ctx), "settings/planner") || a.Cfg.Catalog.Planner.Guidance != text {
		t.Fatalf("internal whitespace conflict not preserved: %q / %q", a.FilesError(ctx), a.Cfg.Catalog.Planner.Guidance)
	}
	restart(material)
	material = strings.Replace(material, planner, "planner:\n  model: gpt-6-luna\n", 1)
	restart(material)
	if !strings.Contains(a.FilesError(ctx), "settings/planner") || a.Cfg.Catalog.Planner.Model != "gpt-6-luna" {
		t.Fatalf("sibling edit lost the conflict or the new model: %q / %s", a.FilesError(ctx), a.Cfg.Catalog.Planner.Model)
	}
	caughtUp := strings.Replace(material, "     Preserve", "      Preserve", 1)
	restart(caughtUp)
	if a.FilesError(ctx) != "" {
		t.Fatalf("false newline conflict: %q", a.FilesError(ctx))
	}
	if _, err := st.GetKV(ctx, marker); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("marker should be retired: %v", err)
	}
	exported, err := a.ExportAppliedImprovements(ctx)
	if err != nil || strings.Contains(exported, "planner:") {
		t.Fatalf("settled proposal still exported: %q (%v)", exported, err)
	}
	revisions, err := st.ListPromptRevisions(ctx, TargetPlanner, "guidance", 10)
	if err != nil || len(revisions) != 1 {
		t.Fatalf("EOF change created a prompt revision: %v (%v)", revisions, err)
	}
	// Recreate an upgrade from a stored conflict with files already caught up.
	m := &appliedFields{ProposalIDs: []string{p.ID}, Fields: [][]string{{"guidance"}}, Conflicts: [][]string{{"guidance"}}}
	if err := st.SetKV(ctx, marker, m.json()); err != nil {
		t.Fatal(err)
	}
	restart(caughtUp)
	if _, err := st.GetKV(ctx, marker); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unchanged files should retire old markers: %v", err)
	}
	if a.FilesError(ctx) != "" {
		t.Fatalf("false conflict survived restart: %q", a.FilesError(ctx))
	}
	restart(strings.Replace(caughtUp, "First line.", "Future edit.", 1))
	if got := a.Cfg.Catalog.Planner.Guidance; got != "Future edit.\n  Preserve internal indentation.\n" {
		t.Fatalf("later file edit did not take effect: %q", got)
	}
}
