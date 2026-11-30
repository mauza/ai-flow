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

func TestFilesBeatTheEmbeddedCatalog(t *testing.T) {
	dir, st := configDir(t), openStore(t)
	startBase(t, st, dir, baseCatalog("v1", "same"))
	editFile(t, dir, "planner:\n", filesPreset("pinned"))
	a, _ := startBase(t, st, dir, baseCatalog("v1", "same"))
	if a.Cfg.Current().Catalog.Presets["base-check"].Prompt != "pinned" {
		t.Fatal("the files' own change applies")
	}
	// The release changes the entry, but the files did not: the base replaces it.
	a, _ = startBase(t, st, dir, baseCatalog("v2", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "v2" {
		t.Fatalf("a base change to an entry the files did not change applies: %q", got)
	}
	// Both change it in the same start: the files win.
	editFile(t, dir, "prompt: pinned", "prompt: files-v3")
	a, stored := startBase(t, st, dir, baseCatalog("v3", "same"))
	if got := a.Cfg.Current().Catalog.Presets["base-check"].Prompt; got != "files-v3" {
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
