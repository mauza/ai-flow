package app_test

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/github/githubtest"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/storymap"
	"github.com/mauza/ai-flow/internal/workspace"
)

func TestHoneMapsClosesShippedWorkValidatesAndCommits(t *testing.T) {
	ctx := t.Context()
	repo := githubtest.New("acme", "demo", map[string]string{
		"README.md":                   "# Demo\nCore feature set: search and alerts.",
		"product/README.md":           "# Demo Product\n## Mission\nMake civic bills legible.\n## Vision\nEvery resident understands state bills in 20 minutes a week.\n",
		"product/decisions/policy.md": "# Binding Policy\nInterrupted rounds never consume daily eligibility.\n",
		"product/user-story-maps/core/map.yaml": `title: Core Loop
journey:
  - id: discover
    title: Discover
    activities:
      - id: read
        title: Read bills
releases:
  - id: r1
    title: R1
    goal: Ship first loop
    status: in_progress
  - id: r2
    title: R2
    goal: Next slice
    status: planned
`,
		"product/user-story-maps/core/tasks/shipped-card.yaml": `title: Public bill page
activity: read
release: r1
order: 1
status: todo
`,
		"product/user-story-maps/ops/map.yaml": `title: Quality & Ops
journey:
  - id: reliability
    title: Reliability
    activities:
      - id: test
        title: Resilience tests
releases:
  - id: r1
    title: R1
    status: in_progress
`,
	})
	ghSrv := httptest.NewServer(repo)
	defer ghSrv.Close()
	gh := github.New(ghSrv.URL, "test-token")

	// First LLM reply tries to edit a pending-sync done task, delete its parent directory, and touch product/README.md; all must be rejected in one pass.
	badReply := `{"summary": "bad edit", "changes": [{"path": "product/user-story-maps/core/tasks/shipped-card.yaml", "content": "title: Overwritten\nactivity: read\nrelease: r1\norder: 1\nstatus: done\n"}, {"path": "product/user-story-maps/core/tasks", "content": null}, {"path": "product/README.md", "content": "overwritten"}]}`
	goodReply := `{"summary": "Closed shipped R1 and added next R2 card", "changes": [{"path": "product/user-story-maps/core/tasks/follow-up.yaml", "content": "title: Local impact card\nactivity: read\nrelease: r2\norder: 1\nstatus: todo\ndepends_on:\n  - shipped-card\nacceptance:\n  - Shows coarse locality summary\n"}]}`
	model := &fakeModel{replies: []string{badReply, goodReply}}

	a := assistantApp(t, model)
	a.GitHub = gh
	a.Engine = engine.New(a.Cfg, a.Store, nil, hub.New(), nil)
	a.Workspaces = workspace.New(t.TempDir(), gh, store.Now)
	a.Cfg.Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/acme/demo.git"
	a.Cfg.Projects["sandbox"].Spec.Base = "main"
	a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
		Name:     "hone-storymaps",
		Every:    flow.Duration{Duration: 12 * time.Hour},
		HoneMaps: &config.ScheduleHoneMaps{ActiveMaps: 2, MinReadyTasks: 2, MaxNewTasks: 3},
	}}

	// Seed a succeeded run covering core/shipped-card so deterministic sync closes it.
	if _, err := a.Workspaces.Ensure(ctx, "sandbox", workspace.Source{Repo: github.Repo{Host: "github.com", Owner: "acme", Name: "demo"}, Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	sent, err := a.SendToFlow(ctx, "sandbox", "core", "task", "shipped-card", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CreateRun(ctx, &store.Run{
		ID: "r-shipped", FlowName: "shipped-card", FlowVersion: 1, TaskID: sent.ID,
		Project: "sandbox", Status: store.RunSucceeded, PRURL: "https://github.com/acme/demo/pull/42",
		Branch: "ai-flow/shipped", Base: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.Engine.UpsertLedger(ctx, "sandbox", engine.LedgerEntry{
		Key: "shipped-card", Title: "Public bill page", Status: engine.LedgerShipped, PRURL: "https://github.com/acme/demo/pull/42",
	}); err != nil {
		t.Fatal(err)
	}

	// A pending edit outside honing's files (say an unpushed changelog) must
	// stay local when honing commits.
	if err := a.Workspaces.Write("sandbox", "product/CHANGELOG.md", []byte("unpushed\n")); err != nil {
		t.Fatal(err)
	}

	st, err := a.TriggerSchedule(ctx, "sandbox", "hone-storymaps", false)
	if err != nil {
		t.Fatalf("hone_maps trigger failed: %v", err)
	}
	if st.LastStatus != "started" {
		t.Fatalf("want started, got %+v", st)
	}

	// Verify model received mission/vision, repo README, and retried after bad path.
	calls := model.calls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 LLM calls (initial + repair), got %d", len(calls))
	}
	for _, want := range []string{
		"Make civic bills legible",
		"Interrupted rounds never consume daily eligibility",
		"Core feature set: search and alerts",
		"https://github.com/acme/demo/pull/42",
		"Completed (done) tasks in core (1, preserved untouched)",
	} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, want := range []string{"is a done task", "cannot delete directory", "product/README.md"} {
		if !strings.Contains(calls[1], want) {
			t.Errorf("repair prompt missing %q, got: %s", want, calls[1])
		}
	}

	// Verify the remote repo got the committed story-map updates:
	// 1. shipped-card is now done with PR note
	// 2. r1 is now released
	// 3. follow-up was created
	// 4. product/README.md stayed untouched
	files := repo.Files()
	if _, ok := files["product/CHANGELOG.md"]; ok {
		t.Fatal("honing committed an unrelated pending file")
	}
	if ws, _ := a.Workspaces.Status("sandbox"); ws == nil || len(ws.Changes) != 1 || ws.Changes[0].Path != "product/CHANGELOG.md" {
		t.Fatalf("pending edit should remain: %+v", ws)
	}
	if !strings.Contains(files["product/README.md"], "Make civic bills legible") {
		t.Fatalf("product/README.md must remain untouched: %q", files["product/README.md"])
	}
	loaded, err := storymap.Load(a.Workspaces.WorkDir("sandbox"), "core")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Problems) != 0 {
		t.Fatalf("honed map has problems: %v", loaded.Problems)
	}
	if r1 := loaded.Map.Release("r1"); r1 == nil || r1.Status != "released" {
		t.Fatalf("expected r1 released, got %+v", r1)
	}
	byID := map[string]storymap.Task{}
	for _, tk := range loaded.Tasks {
		byID[tk.ID] = tk
	}
	if byID["shipped-card"].Status != "done" || !strings.Contains(byID["shipped-card"].OutcomeNote, "pull/42") {
		t.Fatalf("shipped-card not closed cleanly: %+v", byID["shipped-card"])
	}
	if byID["follow-up"].Status != "todo" || len(byID["follow-up"].DependsOn) != 1 || byID["follow-up"].DependsOn[0] != "shipped-card" {
		t.Fatalf("follow-up not added cleanly: %+v", byID["follow-up"])
	}
}

func TestHoneMapsSurfacesAttemptExhaustedCards(t *testing.T) {
	ctx := t.Context()
	repo := githubtest.New("acme", "demo", map[string]string{
		"product/README.md": "# Demo\n## Mission\nShip useful work.\n",
		"product/user-story-maps/core/map.yaml": `title: Core
journey:
  - id: build
    title: Build
    activities:
      - id: ship
        title: Ship
releases:
  - id: r1
    title: R1
    status: in_progress
`,
		"product/user-story-maps/core/tasks/stuck-card.yaml": `title: Flaky card
activity: ship
release: r1
order: 1
status: todo
`,
		"product/user-story-maps/core/tasks/dependent-card.yaml": `title: Dependent card
activity: ship
release: r1
order: 2
status: todo
depends_on:
  - stuck-card
`,
	})
	ghSrv := httptest.NewServer(repo)
	defer ghSrv.Close()
	gh := github.New(ghSrv.URL, "test-token")

	model := &fakeModel{replies: []string{`{"summary": "No edits needed", "changes": []}`}}
	a := assistantApp(t, model)
	a.GitHub = gh
	a.Engine = engine.New(a.Cfg, a.Store, nil, hub.New(), nil)
	a.Workspaces = workspace.New(t.TempDir(), gh, store.Now)
	a.Cfg.Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/acme/demo.git"
	a.Cfg.Projects["sandbox"].Spec.Base = "main"
	a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{
		{
			Name:     "storymap-core",
			Every:    flow.Duration{Duration: 6 * time.Hour},
			StoryMap: &config.ScheduleStoryMap{Map: "core", MaxAttempts: 2},
		},
		{
			Name:     "hone-storymaps",
			Every:    flow.Duration{Duration: 12 * time.Hour},
			HoneMaps: &config.ScheduleHoneMaps{ActiveMaps: 1, MinReadyTasks: 2, MaxNewTasks: 3},
		},
	}

	if _, err := a.Workspaces.Ensure(ctx, "sandbox", workspace.Source{Repo: github.Repo{Host: "github.com", Owner: "acme", Name: "demo"}, Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	// Seed 2 failed attempts on stuck-card so it hits max_attempts=2.
	for i := 0; i < 2; i++ {
		if i > 0 {
			time.Sleep(2 * time.Millisecond)
		}
		sent, err := a.SendToFlow(ctx, "sandbox", "core", "task", "stuck-card", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Store.UpdateTask(ctx, sent.ID, map[string]any{
			"status": store.TaskFailed,
			"error":  "check failed: missing runtime",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Storymap schedule must skip and report the attempt-exhausted count.
	schedState, err := a.TriggerSchedule(ctx, "sandbox", "storymap-core", true)
	if err != nil {
		t.Fatalf("storymap schedule failed: %v", err)
	}
	if schedState.LastStatus != "skipped" || !strings.Contains(schedState.LastReason, "1 todo task(s) exhausted max attempts") {
		t.Fatalf("want skipped with exhausted count, got %+v", schedState)
	}

	// Hone prompt must clearly surface 0 ready tasks, stuck-card exhausted, and dependent-card waiting on stuck-card.
	if _, err := a.TriggerSchedule(ctx, "sandbox", "hone-storymaps", false); err != nil {
		t.Fatalf("hone_maps failed: %v", err)
	}
	calls := model.calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(calls))
	}
	for _, want := range []string{
		"Ready to schedule now: 0",
		"Attempt-exhausted todo tasks",
		"stuck-card (2/2 failed attempts)",
		"dependent-card (needs: stuck-card)",
	} {
		if !strings.Contains(calls[0], want) {
			t.Errorf("hone prompt missing %q\nprompt:\n%s", want, calls[0])
		}
	}
}

func TestHoneMapsOmitsReadinessWithoutStoryMapScheduleAndTracksActiveCards(t *testing.T) {
	ctx := t.Context()
	repo := githubtest.New("acme", "demo", map[string]string{
		"product/README.md": "# Demo\n## Mission\nShip.\n",
		"product/user-story-maps/core/map.yaml": `title: Core
journey:
  - id: build
    title: Build
    activities:
      - id: ship
        title: Ship
releases:
  - id: r1
    title: R1
    status: in_progress
  - id: r0
    title: R0
    status: released
`,
		"product/user-story-maps/core/tasks/active-card.yaml": `title: Active card
activity: ship
release: r1
order: 1
status: todo
`,
		"product/user-story-maps/core/tasks/canceled-card.yaml": `title: Canceled card
activity: ship
release: r1
order: 2
status: todo
`,
		"product/user-story-maps/core/tasks/old-card.yaml": `title: Released slice card
activity: ship
release: r0
order: 1
status: todo
`,
	})
	ghSrv := httptest.NewServer(repo)
	defer ghSrv.Close()
	gh := github.New(ghSrv.URL, "test-token")

	model := &fakeModel{replies: []string{
		`{"summary": "No edits", "changes": []}`,
		`{"summary": "No edits", "changes": []}`,
	}}
	a := assistantApp(t, model)
	a.GitHub = gh
	a.Workspaces = workspace.New(t.TempDir(), gh, store.Now)
	a.Cfg.Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/acme/demo.git"
	a.Cfg.Projects["sandbox"].Spec.Base = "main"
	// Case 1: only hone-storymaps configured, no storymap schedule -> no Scheduler readiness section.
	a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
		Name:     "hone-storymaps",
		Every:    flow.Duration{Duration: 12 * time.Hour},
		HoneMaps: &config.ScheduleHoneMaps{ActiveMaps: 1, MinReadyTasks: 1, MaxNewTasks: 1},
	}}
	if _, err := a.Workspaces.Ensure(ctx, "sandbox", workspace.Source{Repo: github.Repo{Host: "github.com", Owner: "acme", Name: "demo"}, Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.TriggerSchedule(ctx, "sandbox", "hone-storymaps", false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(model.calls()[0], "## Scheduler readiness") {
		t.Fatalf("unexpected Scheduler readiness section when no storymap schedule covers the map")
	}

	// Case 2: add storymap schedule, seed active task on active-card and 2 failures on out-of-scope old-card.
	a.Cfg.Projects["sandbox"].Spec.Schedules = append(a.Cfg.Projects["sandbox"].Spec.Schedules, config.ProjectSchedule{
		Name:     "storymap-core",
		Every:    flow.Duration{Duration: 6 * time.Hour},
		StoryMap: &config.ScheduleStoryMap{Map: "core", MaxAttempts: 2},
	})
	if _, err := a.SendToFlow(ctx, "sandbox", "core", "task", "active-card", "", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	canceledTask, err := a.SendToFlow(ctx, "sandbox", "core", "task", "canceled-card", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CreateRun(ctx, &store.Run{
		ID: "r-canceled", FlowName: "canceled-card", FlowVersion: 1, TaskID: canceledTask.ID,
		Project: "sandbox", Status: store.RunCanceled, Branch: "ai-flow/canceled", Base: "main",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		time.Sleep(2 * time.Millisecond)
		sent, err := a.SendToFlow(ctx, "sandbox", "core", "task", "old-card", "", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Store.UpdateTask(ctx, sent.ID, map[string]any{"status": store.TaskFailed, "error": "boom"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.TriggerSchedule(ctx, "sandbox", "hone-storymaps", true); err != nil {
		t.Fatal(err)
	}
	prompt := model.calls()[1]
	for _, want := range []string{
		"Ready to schedule now: 0 (existing work is active or in retry cooldown)",
		"In-flight or open/unverified PR: active-card",
		"Canceled (scheduler will NOT pick these up again): canceled-card",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q, got:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "old-card (2/2 failed attempts)") {
		t.Errorf("out-of-scope released card old-card should not be reported as attempt-exhausted:\n%s", prompt)
	}
}
