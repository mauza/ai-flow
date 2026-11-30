package app

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/github/githubtest"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/workspace"
)

const narrative = "The week moved the project toward its mission with one shipped page and one rollback. The biggest problem to fix next is the flaky CI check."

func mark(t *testing.T, a *App, run *store.Run, fields map[string]any) {
	t.Helper()
	if err := a.Store.UpdateRun(context.Background(), run.ID, fields); err != nil {
		t.Fatal(err)
	}
}

func TestChangelogEntryFromRuns(t *testing.T) {
	a, _ := reportApp(t, narrative)
	ctx := context.Background()

	task := &store.Task{ID: "t-card", Project: "sandbox", Title: "Bill pages link to related bills", Source: "storymap"}
	if err := a.CreateTask(ctx, task, false); err != nil {
		t.Fatal(err)
	}
	scope, _ := json.Marshal(map[string]any{"map": "core", "kind": "task", "id": "related", "tasks": []string{"related"}})
	if err := a.Store.SetKV(ctx, kvScope("sandbox", "core", task.ID), string(scope)); err != nil {
		t.Fatal(err)
	}

	shipped := releaseRun(t, a, "shipped", store.RunSucceeded, "ship:merged", "live:deployed", "soak:healthy")
	mark(t, a, shipped, map[string]any{"task_id": task.ID, "pr_url": "https://github.com/o/r/pull/7"})
	back := releaseRun(t, a, "back", store.RunFailed, "ship:merged", "live:deployed", "soak:degraded", "back:rolled_back")
	mark(t, a, back, map[string]any{"pr_url": "https://github.com/o/r/pull/8", "error": "error rate doubled after the release"})
	for i, e := range []string{"ci failed on abc1234 after 3 attempts", "ci failed on def5678 after 4 attempts"} {
		r := releaseRun(t, a, "red"+string(rune('a'+i)), store.RunFailed, "ci:failed")
		mark(t, a, r, map[string]any{"error": e})
	}
	waits := releaseRun(t, a, "waits", store.RunSucceeded)
	mark(t, a, waits, map[string]any{"pr_url": "https://github.com/o/r/pull/9"})
	if err := a.Engine.UpsertLedger(ctx, "sandbox", engine.LedgerEntry{Key: "retry-ci", Title: "Retry flaky CI", Status: engine.LedgerShipped, PRURL: "https://github.com/o/r/pull/7"}); err != nil {
		t.Fatal(err)
	}
	a.saveScheduleState(ctx, "sandbox", "improve", ScheduleState{LastStatus: "skipped", LastReason: "2 ai-flow pull request(s) wait to be merged or closed (max 2)"})
	a.Cfg.Current().Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{Name: "improve", Every: flow.Duration{Duration: time.Hour}, Flow: "x"}}

	e, err := a.buildChangelogEntry(ctx, "sandbox", config.ProjectChangelog{}, 0, time.Now().Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		narrative,
		"### Shipped\n\n- [Bill pages link to related bills](https://github.com/o/r/pull/7) (card core/related)",
		"### Rolled back or reverted\n\n- [back](https://github.com/o/r/pull/8): error rate doubled after the release",
		"- ci failed on # after # attempts (2 run(s): ",
		"### Stalled schedules (state when written)\n\n- improve: 2 ai-flow pull request(s) wait",
		"pull request waits",
		"### Improvement ledger\n\n- [shipped] Retry flaky CI https://github.com/o/r/pull/7",
	} {
		if !strings.Contains(e.Markdown, want) {
			t.Errorf("entry missing %q:\n%s", want, e.Markdown)
		}
	}
	t.Logf("\n## %s\n\n%s", e.Heading, e.Markdown)
}

func TestChangelogWithoutModelIsJustFacts(t *testing.T) {
	a, _ := reportApp(t, "unused")
	a.LLM = nil
	ctx := context.Background()
	r := releaseRun(t, a, "red", store.RunFailed, "ci:failed")
	mark(t, a, r, map[string]any{"error": "boom"})
	e, err := a.buildChangelogEntry(ctx, "sandbox", config.ProjectChangelog{}, 0, time.Now().Add(time.Hour).UnixMilli())
	if err != nil || !strings.HasPrefix(e.Markdown, "### Failed runs, by cause") {
		t.Fatalf("%v\n%s", err, e.Markdown)
	}
	empty, _ := a.buildChangelogEntry(ctx, "sandbox", config.ProjectChangelog{}, 0, 1000)
	if empty.Markdown != "No autonomous work finished in this period." {
		t.Fatalf("%q", empty.Markdown)
	}
}

func TestChangelogOneEntryPerPeriodAndCatchUp(t *testing.T) {
	a, _ := reportApp(t, narrative)
	ctx := context.Background()
	a.Cfg.Current().Projects["sandbox"].Spec.Changelog = &config.ProjectChangelog{}
	mon := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC) // a Monday
	if got := changelogEnd(7*24*time.Hour, mon.Add(3*24*time.Hour)); got != mon.UnixMilli() {
		t.Fatalf("period end %v, want %v", time.UnixMilli(got).UTC(), mon)
	}

	a.writeChangelogs(ctx, mon.Add(2*time.Hour))
	a.writeChangelogs(ctx, mon.Add(30*time.Hour)) // same period: nothing new
	got := a.Engine.Changelog(ctx, "sandbox")
	if len(got) != 1 || got[0].End != mon.UnixMilli() || got[0].Heading != "2026-11-16 to 2026-11-22" {
		t.Fatalf("first: %+v", got)
	}

	// Down for three weeks: one entry covers the gap.
	a.writeChangelogs(ctx, mon.Add(24*24*time.Hour))
	a.writeChangelogs(ctx, mon.Add(25*24*time.Hour))
	got = a.Engine.Changelog(ctx, "sandbox")
	if len(got) != 2 || got[0].Start != mon.UnixMilli() || got[0].Heading != "2026-11-23 to 2026-12-13" {
		t.Fatalf("catch-up: %+v", got)
	}
}

func TestChangelogCommitWritesOnlyTheFile(t *testing.T) {
	a, _ := reportApp(t, narrative)
	ctx := context.Background()
	repo := githubtest.New("acme", "demo", map[string]string{"product/README.md": "# Demo\n## Mission\nHelp.\n", "product/CHANGELOG.md": "hand written\n"})
	srv := httptest.NewServer(repo)
	defer srv.Close()
	a.GitHub = github.New(srv.URL, "t")
	a.Workspaces = workspace.New(t.TempDir(), a.GitHub, store.Now)
	a.Cfg.Current().Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/acme/demo.git"
	a.Cfg.Current().Projects["sandbox"].Spec.Base = "main"
	a.Cfg.Current().Projects["sandbox"].Spec.Changelog = &config.ProjectChangelog{}

	src, err := a.ProductSource("sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Workspaces.Ensure(ctx, "sandbox", src); err != nil {
		t.Fatal(err)
	}
	if err := a.Workspaces.Write("sandbox", "product/notes.md", []byte("a pending human edit\n")); err != nil {
		t.Fatal(err)
	}

	mon := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	a.writeChangelogs(ctx, mon.Add(time.Hour))
	files := repo.Files()
	if !strings.HasPrefix(files["product/CHANGELOG.md"], "# Changelog") || !strings.Contains(files["product/CHANGELOG.md"], "## 2026-11-16 to 2026-11-22") {
		t.Fatalf("changelog not committed: %q", files["product/CHANGELOG.md"])
	}
	if _, ok := files["product/notes.md"]; ok {
		t.Fatal("a pending edit rode along in the changelog commit")
	}
	if st, _ := a.Workspaces.Status("sandbox"); st == nil || len(st.Changes) != 1 || st.Changes[0].Path != "product/notes.md" {
		t.Fatalf("pending edit lost: %+v", st)
	}
	if e := a.Engine.Changelog(ctx, "sandbox"); len(e) != 1 || !e[0].Committed || e[0].CommitSHA == "" {
		t.Fatalf("entry not marked committed: %+v", e)
	}

	// The next period's entry is prepended, newest first.
	a.writeChangelogs(ctx, mon.Add(8*24*time.Hour))
	f := repo.Files()["product/CHANGELOG.md"]
	if i, j := strings.Index(f, "## 2026-11-23"), strings.Index(f, "## 2026-11-16"); i < 0 || j < 0 || i > j {
		t.Fatalf("order: %q", f)
	}
}

func TestChangelogReachesTheHoningPrompt(t *testing.T) {
	a, _ := reportApp(t, narrative)
	ctx := context.Background()
	e := engine.ChangelogEntry{End: 1, Heading: "2026-11-16 to 2026-11-22", Markdown: strings.Repeat("x", 5000)}
	b, _ := json.Marshal(e)
	if err := a.Store.SetKV(ctx, engine.ChangelogKey("sandbox", 1), string(b)); err != nil {
		t.Fatal(err)
	}
	got := engine.ChangelogContext(a.Engine.Changelog(ctx, "sandbox"))
	if !strings.Contains(got, "2026-11-16 to 2026-11-22") || len(got) > 2200 {
		t.Fatalf("%d bytes: %.120s", len(got), got)
	}
	if prompt := a.honeMapsContext(ctx, "sandbox", t.TempDir(), workspace.Source{}, false, nil, nil); !strings.Contains(prompt, "## Latest project changelog entry (2026-11-16 to 2026-11-22)") {
		t.Fatalf("honing context lacks the changelog:\n%s", prompt)
	}
}
