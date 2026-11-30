package app_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/deploy"
	"github.com/mauza/ai-flow/internal/app"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// baseCatalog is a stand-in for the catalog shipped with the binary.
func baseCatalog(prompt, other string) []byte {
	return []byte(fmt.Sprintf(`apiVersion: ai-flow/v1alpha1
kind: Catalog
presets:
  base-check:
    category: discovery
    description: a base preset
    type: llm
    prompt: %s
    outputs: { summary: string }
    outcomes: [ok]
  base-other:
    category: discovery
    description: %s
    type: llm
    prompt: other
    outputs: { summary: string }
    outcomes: [ok]
`, prompt, other))
}

func filesPreset(prompt string) string {
	return `presets:
  base-check:
    category: discovery
    description: from the files
    type: llm
    prompt: ` + prompt + `
    outputs: { summary: string }
    outcomes: [ok]
planner:
`
}

func startBase(t *testing.T, st *store.Store, dir string, base []byte) (*app.App, *app.StoredConfig) {
	t.Helper()
	files, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg, stored, err := app.LoadStoredConfigWithBase(t.Context(), st, files, base)
	if err != nil {
		t.Fatal(err)
	}
	return &app.App{Cfg: cfg, Store: st, Hub: hub.New()}, stored
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestEmbeddedCatalogLayersUnderTheFiles(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	a, stored := startBase(t, st, dir, baseCatalog("v1", "same"))
	if !stored.Seeded || a.Cfg.Current().Catalog.Presets["base-check"] == nil {
		t.Fatalf("first start seeds the base too: %+v", stored)
	}
	for name, desc := range map[string]string{"base-check": "ui edit", "base-other": "ui edit other"} {
		if _, err := a.EditConfig(t.Context(), false, app.ConfigEdit{Section: "presets", Name: name,
			YAML: "category: discovery\ndescription: " + desc + "\ntype: llm\nprompt: ui\noutputs: { summary: string }\noutcomes: [ok]\n"}); err != nil {
			t.Fatal(err)
		}
	}

	// Unchanged base: nothing applied.
	a, stored = startBase(t, st, dir, baseCatalog("v1", "same"))
	if len(stored.FromFiles) != 0 || a.Cfg.Current().Catalog.Presets["base-check"].Description != "ui edit" {
		t.Fatalf("unchanged base: %+v", stored)
	}

	// A new release changes one preset: it replaces the DB entry; the other keeps its UI edit.
	a, stored = startBase(t, st, dir, baseCatalog("v2", "same"))
	cfg := a.Cfg.Current()
	if got := strings.Join(stored.FromFiles, ","); got != "presets base-check" {
		t.Fatalf("from files: %q (%s)", got, stored.Error)
	}
	if cfg.Catalog.Presets["base-check"].Prompt != "v2" || cfg.Catalog.Presets["base-other"].Description != "ui edit other" {
		t.Fatal("changed entry not applied, or the unchanged entry lost its UI edit")
	}
}

func TestEmbeddedCatalogFirstSightOnlyRecords(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	startBase(t, st, dir, nil) // an install from before the base existed
	a, stored := startBase(t, st, dir, baseCatalog("v1", "same"))
	if len(stored.FromFiles) != 0 || a.Cfg.Current().Catalog.Presets["base-check"] != nil {
		t.Fatalf("the first base only records: %+v", stored)
	}
	a, stored = startBase(t, st, dir, baseCatalog("v2", "same"))
	if len(stored.FromFiles) != 1 || a.Cfg.Current().Catalog.Presets["base-check"].Prompt != "v2" {
		t.Fatalf("a later change applies: %+v", stored)
	}
}

// filesCopy is base-check exactly as baseCatalog writes it: what a deployment
// that copies the repo catalog into its files carries.
func filesCopy(prompt string) string {
	return `presets:
  base-check:
    category: discovery
    description: a base preset
    type: llm
    prompt: ` + prompt + `
    outputs: { summary: string }
    outcomes: [ok]
planner:
`
}

// A deliberate override in the files (content differs from the embedded entry
// as last applied) is owned by the files: a release changing the entry does
// not replace it.
func TestFilesOverrideBeatsEmbeddedChange(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	editFile(t, dir, "planner:\n", filesPreset("pinned"))
	startBase(t, st, dir, baseCatalog("v1", "same")) // first adoption: the files own it
	a, stored := startBase(t, st, dir, baseCatalog("v2", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "pinned" || len(stored.FromFiles) != 0 {
		t.Fatalf("override replaced: %q %+v", got, stored)
	}
	a, _ = startBase(t, st, dir, baseCatalog("v3", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "pinned" {
		t.Fatalf("override replaced later: %q", got)
	}
	// Editing the override in the files still applies.
	editFile(t, dir, "prompt: pinned", "prompt: pinned-2")
	a, _ = startBase(t, st, dir, baseCatalog("v3", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "pinned-2" {
		t.Fatalf("file edit: %q", got)
	}
}

// A verbatim (stale) copy of the embedded entry in the files is not an
// override: each release's change applies, however many releases pass.
func TestStaleVerbatimCopyInFilesDoesNotBlockEmbeddedChange(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	editFile(t, dir, "planner:\n", filesCopy("v1"))
	startBase(t, st, dir, baseCatalog("v1", "same"))
	for _, v := range []string{"v2", "v3"} {
		a, stored := startBase(t, st, dir, baseCatalog(v, "same"))
		if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != v {
			t.Fatalf("%s did not apply over the stale copy: %q (%s)", v, got, stored.Error)
		}
	}
}

// A UI edit is replaced by an embedded change like any file change.
func TestEmbeddedChangeReplacesUIEditOfAStaleCopy(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	editFile(t, dir, "planner:\n", filesCopy("v1"))
	a, _ := startBase(t, st, dir, baseCatalog("v1", "same"))
	if _, err := a.EditConfig(t.Context(), false, app.ConfigEdit{Section: "presets", Name: "base-check",
		YAML: "category: discovery\ndescription: ui\ntype: llm\nprompt: ui\noutputs: { summary: string }\noutcomes: [ok]\n"}); err != nil {
		t.Fatal(err)
	}
	a, _ = startBase(t, st, dir, baseCatalog("v1", "same"))
	if a.Cfg.Current().Catalog.Presets["base-check"].Prompt != "ui" {
		t.Fatal("unchanged: UI edit kept")
	}
	a, _ = startBase(t, st, dir, baseCatalog("v2", "same"))
	if a.Cfg.Current().Catalog.Presets["base-check"].Prompt != "v2" {
		t.Fatal("changed embedded entry replaces the DB entry")
	}
}

// When the files change the entry in the same start as the release, the files win.
func TestFilesChangeBeatsEmbeddedChange(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	editFile(t, dir, "planner:\n", filesCopy("v1"))
	startBase(t, st, dir, baseCatalog("v1", "same"))
	editFile(t, dir, "prompt: v1", "prompt: files-v2")
	a, stored := startBase(t, st, dir, baseCatalog("v2", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "files-v2" {
		t.Fatalf("both changed the entry, files must win: %q (%s)", got, stored.Error)
	}
}

func TestInvalidEmbeddedCatalogLeavesTheDatabaseAlone(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	a, _ := startBase(t, st, dir, baseCatalog("v1", "same"))
	if _, err := a.EditConfig(t.Context(), false, app.ConfigEdit{Section: "models", Name: "gpt-6-luna", YAML: "upstream: home\nmodel: gpt-6-luna\nnotes: ui\n"}); err != nil {
		t.Fatal(err)
	}
	bad := []byte(strings.Replace(string(baseCatalog("v2", "same")), "type: llm\n    prompt: v2", "type: llm\n    bogus_field: 1\n    prompt: v2", 1))
	a, stored := startBase(t, st, dir, bad)
	if stored.Error == "" || len(stored.FromFiles) != 0 {
		t.Fatalf("expected an error and nothing applied: %+v", stored)
	}
	cfg := a.Cfg.Current()
	if cfg.Catalog.Presets["base-check"].Prompt != "v1" || cfg.Catalog.Models["gpt-6-luna"].Notes != "ui" {
		t.Fatal("database changed")
	}
	if a.FilesError(t.Context()) == "" {
		t.Fatal("the error is surfaced")
	}
}

// The catalog shipped in the binary must stand alone.
func TestShippedCatalogStandsAlone(t *testing.T) {
	if strings.Contains(string(deploy.Catalog), "prompt_file:") || strings.Contains(string(deploy.Catalog), "\n    path:") {
		t.Fatal("the embedded catalog must inline prompts and skills")
	}
	files, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	cfg, stored, err := app.LoadStoredConfigWithBase(t.Context(), openStore(t), files, deploy.Catalog)
	if err != nil || stored.Error != "" {
		t.Fatalf("%v %+v", err, stored)
	}
	if len(cfg.Catalog.Presets) == 0 {
		t.Fatal("no presets")
	}
}
