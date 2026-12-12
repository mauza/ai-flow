package app

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
)

// Keep the release baseline separate from the files baseline: a stale copy in
// the deployment must not become the record of what the binary last shipped.
const embeddedCatalogBaseline = "config/embedded/catalog"

func releaseCatalog(version string) string {
	return strings.ReplaceAll(`kind: Catalog
presets:
  shipped: {prompt: prompt-VERSION}
templates:
  shipped:
    description: template-VERSION
    outcomes: [done]
    start: work
    nodes:
      work: {type: llm, prompt: Do the work, outcomes: [done], next: {done: $out.done}}
skills:
  shipped:
    files: {SKILL.md: skill-VERSION}
models:
  main: {upstream: fixture, model: model-VERSION}
runtimes:
  main: {image: example.invalid/runner:VERSION}
grants:
  main: {kind: git, url: 'https://example.invalid/VERSION.git', modes: [read]}
planner: {model: main, guidance: guidance-VERSION}
`, "VERSION", version)
}

func catalogInput(t *testing.T, name, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func catalogEnvironment(t *testing.T) string {
	t.Helper()
	return catalogInput(t, "environment", `kind: Environment
llm:
  upstreams:
    fixture: {baseUrl: 'http://127.0.0.1:1/v1'}
`)
}

func loadReleaseCatalog(embedded, env, deployment string) (*config.Config, error) {
	doc, err := os.ReadFile(embedded)
	if err != nil {
		return nil, err
	}
	return config.LoadWithEmbeddedCatalog(string(doc), env, deployment)
}

func catalogStore(t *testing.T, path string) *store.Store {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func startReleaseCatalog(t *testing.T, st *store.Store, embedded, env, deployment string) *config.Config {
	t.Helper()
	files, err := loadReleaseCatalog(embedded, env, deployment)
	if err != nil {
		t.Fatalf("load valid catalog inputs: %v", err)
	}
	live, report, err := LoadStoredConfig(t.Context(), st, files)
	if err != nil || report == nil || report.Error != "" {
		t.Fatalf("start with valid catalog inputs: report=%+v err=%v", report, err)
	}
	return live.Current()
}

func catalogKV(t *testing.T, st *store.Store, key string) string {
	t.Helper()
	raw, err := st.GetKV(t.Context(), key)
	if err != nil {
		t.Errorf("read %s: %v", key, err)
	}
	return raw
}

func persistedCatalog(t *testing.T, st *store.Store, key string) config.Catalog {
	t.Helper()
	var cat config.Catalog
	if raw := catalogKV(t, st, key); raw != "" {
		if err := yaml.UnmarshalStrict([]byte(raw), &cat); err != nil {
			t.Errorf("decode %s: %v", key, err)
		}
	}
	return cat
}

func presetPrompt(cat config.Catalog, name string) string {
	if p := cat.Presets[name]; p != nil {
		return p.Prompt
	}
	return ""
}

func checkShippedEntries(t *testing.T, source string, cat config.Catalog, version string) {
	t.Helper()
	var template, skill string
	if entry := cat.Templates["shipped"]; entry != nil {
		template = entry.Description
	}
	if entry := cat.Skills["shipped"]; entry != nil {
		skill = entry.Files["SKILL.md"]
	}
	for _, entry := range []struct{ kind, got string }{
		{"prompt", presetPrompt(cat, "shipped")}, {"template", template}, {"skill", skill},
	} {
		if want := entry.kind + "-" + version; entry.got != want {
			t.Errorf("%s: shipped %s = %q, want %q", source, entry.kind, entry.got, want)
		}
	}
}

func TestEmbeddedCatalogRejectsNonMapPresetsWithoutChangingState(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	deployment := catalogInput(t, "deployment", releaseCatalog("v1"))
	live := startReleaseCatalog(t, st, v1, env, deployment)
	snapshot := func() map[string]string {
		state, err := st.ListKV(t.Context(), "config/")
		if err != nil {
			t.Fatal(err)
		}
		// Settings may record a diagnostic, without modifying ownership or data.
		delete(state, kvFilesError)
		return state
	}
	// Seed the last good ownership record even before startup knows how to write it.
	if err := st.SetKV(t.Context(), embeddedCatalogBaseline, releaseCatalog("v1")); err != nil {
		t.Fatal(err)
	}
	before := snapshot()
	bad := catalogInput(t, "invalid-release", "kind: Catalog\npresets: [not-a-map]\n")
	editedDeployment := catalogInput(t, "edited-deployment", releaseCatalog("site"))
	candidate, err := loadReleaseCatalog(bad, env, editedDeployment)
	if err == nil {
		_, _, err = LoadStoredConfig(t.Context(), st, candidate)
	}
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "presets") {
		t.Errorf("want strict rejection mentioning presets, got %v", err)
	}
	checkShippedEntries(t, "live", live.Current().Catalog, "v1")
	checkShippedEntries(t, "stored", persistedCatalog(t, st, kvCatalog), "v1")
	if after := snapshot(); !maps.Equal(before, after) {
		t.Error("invalid release changed stored config or its last good baselines")
	}
}

func TestEmbeddedCatalogUpgradeRollbackWithStaleFiles(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	v2 := catalogInput(t, "release-v2", releaseCatalog("v2"))
	deployment := catalogInput(t, "unchanged-deployment", releaseCatalog("v1"))
	for _, step := range []struct{ name, release, version string }{
		{"first-v1", v1, "v1"}, {"upgrade-v2", v2, "v2"}, {"rollback-v1", v1, "v1"},
	} {
		t.Run(step.name, func(t *testing.T) {
			live := startReleaseCatalog(t, st, step.release, env, deployment)
			checkShippedEntries(t, "live", live.Catalog, step.version)
			checkShippedEntries(t, "stored", persistedCatalog(t, st, kvCatalog), step.version)
			checkShippedEntries(t, "release baseline", persistedCatalog(t, st, embeddedCatalogBaseline), step.version)
			checkShippedEntries(t, "file baseline", persistedCatalog(t, st, kvFilesCatalog), "v1")
		})
	}
}

func TestEmbeddedCatalogRemovingFileOverrideFallsBack(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	withOverride := catalogInput(t, "with-override", "kind: Catalog\npresets:\n  shipped: {prompt: site-prompt}\n  local: {prompt: local-prompt}\n")
	withoutOverride := catalogInput(t, "without-override", "kind: Catalog\npresets:\n  local: {prompt: local-prompt}\n")
	live := startReleaseCatalog(t, st, v1, env, withOverride)
	if got := presetPrompt(live.Catalog, "shipped"); got != "site-prompt" {
		t.Errorf("initial live override = %q, want site-prompt", got)
	}
	if got := presetPrompt(persistedCatalog(t, st, kvFilesCatalog), "shipped"); got != "site-prompt" {
		t.Errorf("initial file baseline override = %q, want site-prompt", got)
	}
	live = startReleaseCatalog(t, st, v1, env, withoutOverride)
	for source, cat := range map[string]config.Catalog{"live": live.Catalog, "stored": persistedCatalog(t, st, kvCatalog)} {
		if got := presetPrompt(cat, "shipped"); got != "prompt-v1" {
			t.Errorf("%s after removing override: shipped prompt = %q, want prompt-v1", source, got)
		}
		if got := presetPrompt(cat, "local"); got != "local-prompt" {
			t.Errorf("%s after removing override: local prompt = %q, want local-prompt", source, got)
		}
	}
	if _, exists := persistedCatalog(t, st, kvFilesCatalog).Presets["shipped"]; exists {
		t.Error("file baseline still claims the removed override")
	}
	checkShippedEntries(t, "release baseline", persistedCatalog(t, st, embeddedCatalogBaseline), "v1")
}

func catalogModel(cat config.Catalog) string {
	if m := cat.Models["main"]; m != nil {
		return m.Model
	}
	return ""
}

func checkDeploymentValues(t *testing.T, source string, cat config.Catalog, version string) {
	t.Helper()
	var grant string
	image := cat.Runtimes["main"].Image
	if g := cat.Grants["main"]; g != nil {
		grant = g.URL
	}
	for field, values := range map[string][2]string{
		"model": {catalogModel(cat), "model-" + version}, "runtime": {image, "example.invalid/runner:" + version},
		"grant": {grant, "https://example.invalid/" + version + ".git"}, "planner guidance": {cat.Planner.Guidance, "guidance-" + version},
	} {
		if values[0] != values[1] {
			t.Errorf("%s: %s = %q, want %q", source, field, values[0], values[1])
		}
	}
}

func TestEmbeddedCatalogPreservesDeliberateFileOverrides(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	v2 := catalogInput(t, "release-v2", releaseCatalog("v2"))
	// Carry stale copies of the shipped entries but deliberately customize the
	// model, runtime, grant and planner guidance in the deployment.
	_, overrides, _ := strings.Cut(releaseCatalog("site"), "models:\n")
	shipped, _, _ := strings.Cut(releaseCatalog("v1"), "models:\n")
	deployment := catalogInput(t, "deployment", shipped+"models:\n"+overrides)
	startReleaseCatalog(t, st, v1, env, deployment)
	live := startReleaseCatalog(t, st, v2, env, deployment)
	stored := persistedCatalog(t, st, kvCatalog)
	checkShippedEntries(t, "live", live.Catalog, "v2")
	checkShippedEntries(t, "stored", stored, "v2")
	checkDeploymentValues(t, "live", live.Catalog, "site")
	checkDeploymentValues(t, "stored", stored, "site")
	checkDeploymentValues(t, "file baseline", persistedCatalog(t, st, kvFilesCatalog), "site")
	checkDeploymentValues(t, "release baseline", persistedCatalog(t, st, embeddedCatalogBaseline), "v2")
}

func TestEmbeddedCatalogOwnershipMetadataRead(t *testing.T) {
	for _, test := range []struct{ name, statement string }{
		{"read-error", `INSERT INTO kv VALUES ('config/embedded/catalog', NULL)`},
		{"undecodable", `INSERT INTO kv VALUES ('config/embedded/catalog', x'ff')`},
		{"missing-adopts", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "catalog.db")
			// Make only the target KV read fail with a real SQLite scan error;
			// the catalog and the rest of the store remain readable and writable.
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if _, err := db.ExecContext(ctx, `CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
				t.Fatal(err)
			}
			if test.statement != "" {
				if _, err := db.ExecContext(ctx, test.statement); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			st := catalogStore(t, path)
			env := catalogEnvironment(t)
			legacy := catalogInput(t, "legacy-files", releaseCatalog("v1"))
			legacyFiles, err := config.Load(env, legacy)
			if err != nil {
				t.Fatal(err)
			}
			legacyDoc, _ := legacyFiles.Docs()
			if err := st.WriteKV(ctx, map[string]string{kvCatalog: string(legacyDoc), kvFilesCatalog: string(legacyDoc)}, nil); err != nil {
				t.Fatal(err)
			}
			rawBefore, readErr := st.GetKV(ctx, embeddedCatalogBaseline)
			switch test.name {
			case "read-error":
				if readErr == nil || errors.Is(readErr, store.ErrNotFound) {
					t.Fatalf("fault not installed: read error = %v", readErr)
				}
			case "undecodable":
				if readErr != nil || rawBefore != "\xff" {
					t.Fatalf("fault not installed: read = %q, %v", rawBefore, readErr)
				}
				if err := yaml.UnmarshalStrict([]byte(rawBefore), &config.Catalog{}); err == nil {
					t.Fatal("fault bytes unexpectedly decode as a catalog")
				}
			case "missing-adopts":
				if !errors.Is(readErr, store.ErrNotFound) {
					t.Fatalf("want missing ownership key before adoption, got %v", readErr)
				}
			}

			v2 := catalogInput(t, "release-v2", releaseCatalog("v2"))
			// An independent file edit must also remain unapplied on an ownership fault.
			deployment := catalogInput(t, "edited-files", strings.Replace(releaseCatalog("v1"), "model-v1", "model-site", 1))
			files, err := loadReleaseCatalog(v2, env, deployment)
			if err != nil {
				t.Fatal(err)
			}
			files.Publish(legacyFiles)
			live, report, err := LoadStoredConfig(ctx, st, files)
			if test.statement == "" {
				if err != nil || report == nil || report.Error != "" {
					t.Fatalf("first adoption: report=%+v err=%v", report, err)
				}
				checkShippedEntries(t, "adopted release baseline", persistedCatalog(t, st, embeddedCatalogBaseline), "v2")
				for source, cat := range map[string]config.Catalog{"live": live.Current().Catalog, "stored": persistedCatalog(t, st, kvCatalog), "file baseline": persistedCatalog(t, st, kvFilesCatalog)} {
					if m := cat.Models["main"]; m == nil || m.Model != "model-site" {
						t.Errorf("%s: missing metadata should adopt and apply the file edit, got model %+v", source, m)
					}
				}
				return
			}
			if err == nil && (report == nil || report.Error == "") {
				t.Error("ownership metadata fault was not reported")
			}
			if got := catalogModel(files.Current().Catalog); got != "model-v1" {
				t.Errorf("ownership fault published the file edit: live model = %q, want model-v1", got)
			}
			if live != nil && catalogModel(live.Catalog) != "model-v1" {
				t.Errorf("ownership fault returned model %q, want model-v1", catalogModel(live.Catalog))
			}
			for _, key := range []string{kvCatalog, kvFilesCatalog} {
				if got := catalogKV(t, st, key); got != string(legacyDoc) {
					t.Errorf("ownership fault changed %s", key)
				}
			}
			if raw, err := st.GetKV(ctx, embeddedCatalogBaseline); raw != rawBefore || fmt.Sprint(err) != fmt.Sprint(readErr) {
				t.Errorf("ownership fault rewrote its metadata: read = %q, %v; was %q, %v", raw, err, rawBefore, readErr)
			}
		})
	}
}

func TestEmbeddedCatalogAdoptsUnchangedLegacyFiles(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	deployment := catalogInput(t, "legacy-files", releaseCatalog("v1"))
	legacy, err := config.Load(env, deployment)
	if err != nil {
		t.Fatal(err)
	}
	if _, report, err := LoadStoredConfig(t.Context(), st, legacy); err != nil || report == nil || !report.Seeded {
		t.Fatalf("seed legacy database: report=%+v err=%v", report, err)
	}
	if _, err := st.GetKV(t.Context(), kvEmbeddedCatalog); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("want no release baseline in legacy database, got %v", err)
	}
	fileBaseline := catalogKV(t, st, kvFilesCatalog)

	// The adopting release shares one preset with the old files but has a
	// different model. Only the matching preset can be recognized as a copy.
	v2Doc := strings.Replace(releaseCatalog("v2"), "  shipped: {prompt: prompt-v2}",
		"  shipped: {prompt: prompt-v1}\n  added: {prompt: added-v2}", 1)
	v3Doc := strings.Replace(releaseCatalog("v3"), "  shipped: {prompt: prompt-v3}",
		"  shipped: {prompt: prompt-v3}\n  added: {prompt: added-v3}", 1)
	for _, step := range []struct{ name, doc, shipped, added string }{
		{"adopt", v2Doc, "prompt-v1", "added-v2"},
		{"upgrade", v3Doc, "prompt-v3", "added-v3"},
	} {
		t.Run(step.name, func(t *testing.T) {
			release := catalogInput(t, "release", step.doc)
			live := startReleaseCatalog(t, st, release, env, deployment)
			for source, cat := range map[string]config.Catalog{"live": live.Catalog, "stored": persistedCatalog(t, st, kvCatalog)} {
				if got := presetPrompt(cat, "shipped"); got != step.shipped {
					t.Errorf("%s: recognized copy = %q, want %q", source, got, step.shipped)
				}
				if got := presetPrompt(cat, "added"); got != step.added {
					t.Errorf("%s: release-only preset = %q, want %q", source, got, step.added)
				}
				if got := catalogModel(cat); got != "model-v1" {
					t.Errorf("%s: unidentifiable legacy override = %q, want model-v1", source, got)
				}
			}
			if got := catalogKV(t, st, kvFilesCatalog); got != fileBaseline {
				t.Error("unchanged deployment file baseline was modified")
			}
			if got := catalogKV(t, st, kvEmbeddedCatalog); got != step.doc {
				t.Error("release baseline did not advance")
			}
		})
	}
}

func TestEmbeddedCatalogKeepsSettingsEdits(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	v2 := catalogInput(t, "release-v2", releaseCatalog("v2"))
	// The deployment only supplies Environment, with no Catalog document.
	live := startReleaseCatalog(t, st, v1, env, env)
	a := &App{Cfg: live, Store: st, Hub: hub.New()}
	if _, err := a.EditConfig(t.Context(), false,
		ConfigEdit{Section: "presets", Name: "shipped", YAML: "prompt: edited in Settings"},
		ConfigEdit{Section: "templates", Name: "shipped"},
	); err != nil {
		t.Fatal(err)
	}
	for _, release := range []string{v2, v1} {
		live = startReleaseCatalog(t, st, release, env, env)
		if got := presetPrompt(live.Catalog, "shipped"); got != "edited in Settings" {
			t.Fatalf("lost Settings prompt: %q", got)
		}
		if _, exists := live.Catalog.Templates["shipped"]; exists {
			t.Fatal("restored the template deleted in Settings")
		}
	}
}

func TestEmbeddedCatalogRejectedMergeKeepsBaselines(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	v1 := catalogInput(t, "release-v1", releaseCatalog("v1"))
	deployment := catalogInput(t, "deployment", releaseCatalog("v1"))
	startReleaseCatalog(t, st, v1, env, deployment)
	before, err := st.ListKV(t.Context(), "config/")
	if err != nil {
		t.Fatal(err)
	}
	v2 := catalogInput(t, "release-v2", strings.Replace(releaseCatalog("v2"), "upstream: fixture", "upstream: unknown", 1))
	files, err := loadReleaseCatalog(v2, env, deployment)
	if err != nil {
		t.Fatal(err)
	}
	live, report, err := LoadStoredConfig(t.Context(), st, files)
	if err != nil || report == nil || !strings.Contains(report.Error, "unknown upstream") {
		t.Fatalf("want a reported reconciliation error, got report=%+v err=%v", report, err)
	}
	checkShippedEntries(t, "fallback", live.Catalog, "v1")
	after, err := st.ListKV(t.Context(), "config/")
	if err != nil {
		t.Fatal(err)
	}
	delete(after, kvFilesError)
	if !maps.Equal(before, after) {
		t.Fatal("failed reconciliation changed persisted config or ownership")
	}
}

func TestEmbeddedCatalogSkipsUnlistedDeploymentOwnedEntries(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	// Embedded catalog ships a demo MCP grant (referencing an MCP server this
	// deployment does not have) and an example model, alongside a shipped preset.
	release := `kind: Catalog
models:
  example-sol: {upstream: fixture, model: example-sol}
grants:
  mcp/word-stats: {kind: mcp, server: demo, tools: [word_stats]}
presets:
  shipped: {prompt: prompt-v1}
`
	// Deployment defines its own models and grants, intentionally omitting the
	// demo MCP grant and example model.
	deployment := `kind: Catalog
models:
  site-sol: {upstream: fixture, model: site-sol}
grants:
  site-repo: {kind: git, url: 'https://example.invalid/site.git', modes: [read]}
presets:
  shipped: {prompt: prompt-v1}
planner: {model: site-sol}
`
	// Seed as a legacy database without embedded baselines (like production).
	legacyFiles, err := config.Load(env, catalogInput(t, "legacy", deployment))
	if err != nil {
		t.Fatal(err)
	}
	if _, report, err := LoadStoredConfig(t.Context(), st, legacyFiles); err != nil || report == nil || !report.Seeded {
		t.Fatalf("seed legacy: report=%+v err=%v", report, err)
	}

	// First adoption with release v1 (matching deployment's shipped preset copy):
	// deployment-owned models/grants must not pull in mcp/word-stats or example-sol.
	live := startReleaseCatalog(t, st, catalogInput(t, "release-v1", release), env, catalogInput(t, "deploy", deployment))
	if _, exists := live.Catalog.Grants["mcp/word-stats"]; exists {
		t.Fatal("unlisted demo grant from embedded catalog was injected on adoption")
	}
	if _, exists := live.Catalog.Models["example-sol"]; exists {
		t.Fatal("unlisted example model from embedded catalog was injected on adoption")
	}
	// Upgrading to release v2 must update shipped presets without injecting demo entries.
	releaseV2 := strings.Replace(release, "prompt-v1", "prompt-v2", 1)
	live = startReleaseCatalog(t, st, catalogInput(t, "release-v2", releaseV2), env, catalogInput(t, "deploy", deployment))
	if _, exists := live.Catalog.Grants["mcp/word-stats"]; exists {
		t.Fatal("unlisted demo grant from embedded catalog was injected on upgrade")
	}
	if _, exists := live.Catalog.Models["example-sol"]; exists {
		t.Fatal("unlisted example model from embedded catalog was injected on upgrade")
	}
	if got := presetPrompt(live.Catalog, "shipped"); got != "prompt-v2" {
		t.Fatalf("shipped preset = %q, want prompt-v2", got)
	}
}

func TestEmbeddedCatalogDeploymentSectionOwnershipTransitions(t *testing.T) {
	st := catalogStore(t, filepath.Join(t.TempDir(), "catalog.db"))
	env := catalogEnvironment(t)
	release := `kind: Catalog
models:
  example-sol: {upstream: fixture, model: example-sol}
grants:
  example-grant: {kind: git, url: 'https://example.invalid/example.git', modes: [read]}
presets:
  shipped: {prompt: prompt-v1}
planner: {model: example-sol}
`
	relPath := catalogInput(t, "release", release)

	// Step 1: Deployment supplies no grants section — inherits example-grant.
	noGrants := catalogInput(t, "no-grants", `kind: Catalog
models:
  example-sol: {upstream: fixture, model: example-sol}
presets:
  shipped: {prompt: prompt-v1}
planner: {model: example-sol}
`)
	live := startReleaseCatalog(t, st, relPath, env, noGrants)
	if _, exists := live.Catalog.Grants["example-grant"]; !exists {
		t.Fatal("step 1: expected inherited example-grant when deployment omits grants section")
	}

	// Step 2: Deployment takes ownership with an explicit empty grants map —
	// previously inherited example-grant must be removed cleanly.
	emptyGrants := catalogInput(t, "empty-grants", `kind: Catalog
models:
  example-sol: {upstream: fixture, model: example-sol}
grants: {}
presets:
  shipped: {prompt: prompt-v1}
planner: {model: example-sol}
`)
	live = startReleaseCatalog(t, st, relPath, env, emptyGrants)
	if _, exists := live.Catalog.Grants["example-grant"]; exists {
		t.Fatal("step 2: taking ownership with grants: {} left inherited example-grant in live catalog")
	}

	// Step 3: Deployment drops grants section ownership — embedded default
	// example-grant must be restored cleanly.
	live = startReleaseCatalog(t, st, relPath, env, noGrants)
	if _, exists := live.Catalog.Grants["example-grant"]; !exists {
		t.Fatal("step 3: dropping grants ownership did not restore example-grant")
	}
}
