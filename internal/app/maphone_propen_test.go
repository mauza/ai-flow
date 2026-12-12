package app_test

import (
	"net/http/httptest"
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

// A run that succeeded by opening a draft nobody merged must not close its
// card: two web-games cards were marked "Shipped via" unmerged drafts, so the
// story-map schedule never picked them again.
func TestHoneMapsKeepsCardsWithUnmergedPROpen(t *testing.T) {
	// The ledger key is the card when one card was sent, the activity when
	// a whole activity was.
	for _, sent := range []struct{ kind, id, prState string }{
		{"task", "draft-card", engine.LedgerPROpen},
		{"activity", "read", engine.LedgerPROpen},
		{"closed", "draft-card", engine.LedgerRejected},
		{"unknown", "draft-card", ""},
	} {
		t.Run(sent.kind, func(t *testing.T) {
			kind := sent.kind
			if kind == "closed" || kind == "unknown" {
				kind = "task"
			}
			keepsCardOpen(t, kind, sent.id, sent.prState)
		})
	}
}

func keepsCardOpen(t *testing.T, kind, id, prState string) {
	ctx := t.Context()
	repo := githubtest.New("acme", "demo", map[string]string{
		"product/README.md": "# Demo\n## Mission\nShip.\n",
		"product/user-story-maps/core/map.yaml": `title: Core
journey:
  - id: discover
    title: Discover
    activities:
      - id: read
        title: Read
releases:
  - id: r1
    title: R1
    status: in_progress
`,
		"product/user-story-maps/core/tasks/draft-card.yaml": "title: Draft card\nactivity: read\nrelease: r1\norder: 1\nstatus: todo\n",
	})
	ghSrv := httptest.NewServer(repo)
	defer ghSrv.Close()
	gh := github.New(ghSrv.URL, "test-token")

	a := assistantApp(t, &fakeModel{replies: []string{`{"summary": "no changes", "changes": []}`}})
	a.GitHub = gh
	a.Engine = engine.New(a.Cfg, a.Store, nil, hub.New(), nil)
	a.Workspaces = workspace.New(t.TempDir(), gh, store.Now)
	a.Cfg.Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/acme/demo.git"
	a.Cfg.Projects["sandbox"].Spec.Base = "main"
	a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
		Name:     "hone-storymaps",
		Every:    flow.Duration{Duration: 12 * time.Hour},
		HoneMaps: &config.ScheduleHoneMaps{ActiveMaps: 1, MinReadyTasks: 1, MaxNewTasks: 1},
	}}
	if _, err := a.Workspaces.Ensure(ctx, "sandbox", workspace.Source{Repo: github.Repo{Host: "github.com", Owner: "acme", Name: "demo"}, Branch: "main"}); err != nil {
		t.Fatal(err)
	}
	sent, err := a.SendToFlow(ctx, "sandbox", "core", kind, id, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Store.CreateRun(ctx, &store.Run{
		ID: "r-draft", FlowName: "draft-card", FlowVersion: 1, TaskID: sent.ID,
		Project: "sandbox", Status: store.RunSucceeded, PRURL: "https://github.com/acme/demo/pull/7",
		Branch: "ai-flow/draft", Base: "main",
	}); err != nil {
		t.Fatal(err)
	}
	if prState != "" {
		if err := a.Engine.UpsertLedger(ctx, "sandbox", engine.LedgerEntry{
			Key: id, Title: "Draft card", Status: prState, PRURL: "https://github.com/acme/demo/pull/7",
		}); err != nil {
			t.Fatal(err)
		}
	}

	attention, err := a.Attention(ctx, "sandbox")
	if err != nil || len(attention.ShippedUnmarked) != 0 {
		t.Fatalf("unmerged PR should not be listed as shipped: %+v (%v)", attention, err)
	}

	// Preserve a manually verified merge, including work sent by activity.
	if prState != "" {
		if err := a.Engine.UpsertLedger(ctx, "sandbox", engine.LedgerEntry{
			Key: id, Status: engine.LedgerShipped,
		}); err != nil {
			t.Fatal(err)
		}
		attention, err = a.Attention(ctx, "sandbox")
		if err != nil || len(attention.ShippedUnmarked) != 1 || attention.ShippedUnmarked[0].RunID != "r-draft" {
			t.Fatalf("verified merge should be listed as shipped: %+v (%v)", attention, err)
		}
		if err := a.Engine.UpsertLedger(ctx, "sandbox", engine.LedgerEntry{
			Key: id, Status: prState,
		}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.TriggerSchedule(ctx, "sandbox", "hone-storymaps", false); err != nil {
		t.Fatalf("hone_maps trigger failed: %v", err)
	}
	loaded, err := storymap.Load(a.Workspaces.WorkDir("sandbox"), "core")
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range loaded.Tasks {
		if tk.ID == "draft-card" && tk.Status != "todo" {
			t.Fatalf("card with an unmerged PR was closed: %+v", tk)
		}
	}
}
