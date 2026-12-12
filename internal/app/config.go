package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

// The catalog and projects are served from SQLite and edited in Settings.
// Startup reconciles the release and deployment baselines against those live
// documents. Environment always comes from files.
const (
	kvCatalog      = "config/catalog"
	kvProject      = "config/project/"
	kvSeededAt     = "config/seeded_at"
	kvFilesCatalog = "config/files/catalog"
	kvFilesProject = "config/files/project/"
	kvFilesError   = "config/files/error"
	kvImpApplied   = "improvement/applied/"
)

// CatalogSections are the catalog's named collections the UI edits entry by entry.
var CatalogSections = []string{"models", "presets", "templates", "runtimes", "harnesses", "grants", "skills"}

// CatalogSettings are the catalog's single-value settings.
var CatalogSettings = []string{"planner", "defaults", "improvement"}

// StoredConfig says how LoadStoredConfig arrived at the config it returned.
type StoredConfig struct {
	Seeded    bool     // first start: the database was filled from the release and files
	FromFiles []string // entries updated from the release or files since the last start
	Protected []string // fields of applied improvement proposals kept over a file change to the same field
	Error     string   // the file changes could not be applied; the database version is served
}

// LoadStoredConfig reconciles and validates all documents before committing
// the live config and its baselines together.
func LoadStoredConfig(ctx context.Context, st *store.Store, files *config.Config) (*config.Config, *StoredConfig, error) {
	fileCat, fileProjects := files.Docs()
	release := files.EmbeddedCatalogYAML()
	releases, err := readReleaseCatalogs(ctx, st, release)
	if err != nil {
		return nil, nil, err
	}
	set := map[string]string{kvFilesCatalog: string(fileCat)}
	for name, d := range fileProjects {
		set[kvFilesProject+name] = string(d)
	}
	if _, err := st.GetKV(ctx, kvRevisionsSince); errors.Is(err, store.ErrNotFound) {
		set[kvRevisionsSince] = strconv.FormatInt(store.Now(), 10)
	} else if err != nil {
		return nil, nil, err
	}
	cat, err := st.GetKV(ctx, kvCatalog)
	if errors.Is(err, store.ErrNotFound) {
		next, err := seedConfig(files, releases)
		if err != nil {
			return nil, nil, err
		}
		doc, _ := next.Docs()
		set[kvCatalog], set[kvSeededAt] = string(doc), strconv.FormatInt(store.Now(), 10)
		for name, d := range fileProjects {
			set[kvProject+name] = string(d)
		}
		releases.save(set, release)
		if err := st.WriteKV(ctx, set, []string{kvFilesError}); err != nil {
			return nil, nil, err
		}
		files.Publish(next)
		return next, &StoredConfig{Seeded: true}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	dbProjects, err := readProjectDocs(ctx, st, kvProject)
	if err != nil {
		return nil, nil, err
	}
	prevCat, err := st.GetKV(ctx, kvFilesCatalog)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, nil, err
	}
	noFileBaseline := errors.Is(err, store.ErrNotFound)
	prev, err := readProjectDocs(ctx, st, kvFilesProject)
	if err != nil {
		return nil, nil, err
	}
	if noFileBaseline {
		// No history of file edits: track them from here, not as new edits.
		prevCat = string(fileCat)
		for name, d := range fileProjects {
			prev[name] = string(d)
		}
	}
	appliedKV, err := st.ListKV(ctx, kvImpApplied)
	if err != nil {
		return nil, nil, err
	}
	protected := map[string]*appliedFields{}
	for k, raw := range appliedKV {
		var f *appliedFields
		if err := json.Unmarshal([]byte(raw), &f); err != nil || f == nil {
			return nil, nil, fmt.Errorf("invalid applied improvement %s: %q", k, raw)
		}
		for _, path := range f.Fields {
			if len(path) == 0 {
				return nil, nil, fmt.Errorf("invalid applied improvement %s: empty field path", k)
			}
		}
		protected[strings.TrimPrefix(k, kvImpApplied)] = f
	}

	merged, mergedProjects, changed, err := mergeFileChanges(cat, dbProjects, prevCat, prev, string(fileCat), fileProjects, protected, releases)
	var next *config.Config
	if err == nil {
		next, err = files.WithDocs([]byte(merged), docList(mergedProjects))
	}
	report := &StoredConfig{}
	if err != nil {
		// Keep serving the database version, and retry on the next start.
		report.Error = fmt.Sprintf("changes in the catalog or config files (%s) were not applied: %v", strings.Join(changed, ", "), err)
		next, err = files.WithDocs([]byte(cat), docList(dbProjects))
		if err != nil {
			return nil, nil, fmt.Errorf("%s; stored config is also invalid: %w", report.Error, err)
		}
		if err := st.SetKV(ctx, kvFilesError, report.Error); err != nil {
			return nil, nil, err
		}
		files.Publish(next)
		return next, report, nil
	}

	del, err := inactiveLimitHoldKeys(ctx, st, next)
	if err != nil {
		return nil, nil, err
	}
	del = append(del, kvFilesError)
	for _, k := range slices.Sorted(maps.Keys(protected)) {
		f := protected[k]
		if len(f.Fields) == 0 {
			del = append(del, kvImpApplied+k)
			continue
		}
		for _, path := range f.Conflicts {
			report.Protected = append(report.Protected, k+" "+strings.Join(path, "."))
		}
		set[kvImpApplied+k] = f.json()
	}
	for name := range prev {
		if _, ok := fileProjects[name]; !ok {
			del = append(del, kvFilesProject+name)
		}
	}
	var superseded []string
	var revisions []*store.PromptRevision
	if len(changed) > 0 {
		set[kvCatalog] = merged
		for name := range dbProjects {
			if _, ok := mergedProjects[name]; !ok {
				del = append(del, kvProject+name)
			}
		}
		for name, d := range mergedProjects {
			set[kvProject+name] = d
		}
		report.FromFiles = changed
		if before, err := files.WithDocs([]byte(cat), docList(dbProjects)); err == nil {
			superseded = comparisonTargetsChanged(before, next)
			revisions = promptRevisions(before, next, "config files", "", "")
		} else {
			// A change can repair invalid stored references. Don't trust
			// comparisons for entries the merge had to replace.
			for _, entry := range changed {
				if name, ok := strings.CutPrefix(entry, "presets "); ok {
					superseded = append(superseded, TargetKey(TargetPreset, name))
				} else if entry == "settings planner" {
					superseded = append(superseded, TargetKey(TargetPlanner, "guidance"))
				}
			}
		}
	}
	releases.save(set, release)
	if err := st.WriteConfig(ctx, set, del, superseded, revisions); err != nil {
		return nil, nil, err
	}
	files.Publish(next)
	return next, report, nil
}

func readProjectDocs(ctx context.Context, st *store.Store, prefix string) (map[string]string, error) {
	rows, err := st.ListKV(ctx, prefix)
	if err != nil {
		return nil, err
	}
	docs := make(map[string]string, len(rows))
	for key, doc := range rows {
		name := strings.TrimPrefix(key, prefix)
		var project config.Project
		if err := yaml.UnmarshalStrict([]byte(doc), &project); err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		if name == "" || project.Metadata.Name != name {
			return nil, fmt.Errorf("decode %s: project metadata.name does not match the key", key)
		}
		docs[name] = doc
	}
	return docs, nil
}

// appliedFields marks the fields of a config entry that applied improvement
// proposals set, until the files carry the same values.
type appliedFields struct {
	ProposalIDs []string   `json:"proposal_ids"`
	Fields      [][]string `json:"fields"`
	// Conflicts are fields the files changed too: the applied value stands.
	Conflicts [][]string `json:"conflicts,omitempty"`
}

func (f *appliedFields) json() string {
	b, _ := json.Marshal(f)
	return string(b)
}

func getField(doc any, path []string) any {
	for _, k := range path {
		m, ok := doc.(map[string]any)
		if !ok {
			return nil
		}
		doc = m[k]
	}
	return doc
}

// setField sets one field of a document, creating the mappings on the way.
func setField(doc map[string]any, path []string, v any) {
	for _, k := range path[:len(path)-1] {
		m, ok := doc[k].(map[string]any)
		if !ok {
			m = map[string]any{}
			doc[k] = m
		}
		doc = m
	}
	if last := path[len(path)-1]; v == nil {
		delete(doc, last)
	} else {
		doc[last] = v
	}
}

// samePromptEnd treats final YAML block line endings as presentation.
func samePromptEnd(a, b any) bool {
	x, xok := a.(string)
	y, yok := b.(string)
	return xok && yok && strings.TrimRight(x, "\r\n") == strings.TrimRight(y, "\r\n")
}

// sameAppliedField applies that comparison to protected prompt fields only.
// Structured fields and skill files retain exact value comparisons.
func sameAppliedField(path []string, a, b any) bool {
	switch strings.Join(path, ".") {
	case "prompt", "instructions", "guidance", "spec.agent.instructions", "spec.planner.guidance":
		if samePromptEnd(a, b) {
			return true
		}
	}
	return sameJSON(a, b)
}

// reconcile drops protections once the files carry the applied value. An
// existing conflict persists until the files catch up, even across restarts
// and edits to other fields.
func (f *appliedFields) reconcile(db, prev, file any) {
	if f == nil {
		return
	}
	var left, conflicts [][]string
	for _, path := range f.Fields {
		dv, fv := getField(db, path), getField(file, path)
		if sameAppliedField(path, dv, fv) {
			continue
		}
		if !sameAppliedField(path, fv, getField(prev, path)) ||
			slices.ContainsFunc(f.Conflicts, func(c []string) bool { return slices.Equal(c, path) }) {
			conflicts = append(conflicts, path)
		}
		left = append(left, path)
	}
	f.Fields, f.Conflicts = left, conflicts
}

// keep overlays the fields still protected after reconciling the file.
func (f *appliedFields) keep(db, prev, file any) any {
	next, ok := file.(map[string]any)
	if f == nil || !ok {
		return file
	}
	f.reconcile(db, prev, next)
	for _, path := range f.Fields {
		setField(next, path, getField(db, path))
	}
	return next
}

// A snapshot fingerprints harness instructions byte for byte. When unrelated
// harness settings land, keep the served spelling of equivalent instructions
// so retiring protection or later merging those settings cannot cause drift.
func keepHarnessInstructions(db, file any) any {
	next, ok := file.(map[string]any)
	if !ok {
		return file
	}
	path := []string{"instructions"}
	dv := getField(db, path)
	if samePromptEnd(dv, getField(next, path)) {
		setField(next, path, dv)
	}
	return next
}

// mergeFileChanges reconciles changed file and release entries into the live
// documents, retaining protected fields (by "section/name"). It returns the
// merged documents and the changed entries
// ("models gpt-6-luna", "projects web-games").
func mergeFileChanges(dbCat string, dbProjects map[string]string, prevCat string, prevProjects map[string]string, fileCat string, fileProjects map[string][]byte, protected map[string]*appliedFields, releases *releaseCatalogs) (string, map[string]string, []string, error) {
	var db, prev, now map[string]any
	for _, x := range []struct {
		src string
		dst *map[string]any
	}{{dbCat, &db}, {prevCat, &prev}, {fileCat, &now}} {
		var typed config.Catalog
		if err := yaml.UnmarshalStrict([]byte(x.src), &typed); err != nil {
			return "", nil, nil, err
		}
		if typed.Kind != "Catalog" {
			return "", nil, nil, fmt.Errorf("expected kind Catalog, got %q", typed.Kind)
		}
		if err := yaml.Unmarshal([]byte(x.src), x.dst); err != nil {
			return "", nil, nil, err
		}
		if *x.dst == nil {
			*x.dst = map[string]any{}
		}
	}
	var changed []string
	dropped := func(key string) {
		if f := protected[key]; f != nil {
			f.Fields, f.Conflicts = nil, nil
		}
	}
	merge := func(section, name string, d map[string]any, prevOwnsSection, fileOwnsSection bool) {
		v, ok := d[name]
		before, after, take := releases.sources(section, name, catalogValue{v, ok},
			catalogEntry(prev, section, name), catalogEntry(now, section, name), prevOwnsSection, fileOwnsSection)
		key := section + "/" + name
		f := protected[key]
		if !take {
			f.reconcile(v, before.value, after.value)
			return
		}
		changed = append(changed, section+" "+name)
		if !after.set {
			dropped(key)
			delete(d, name)
			return
		}
		// The protection overlay mutates mappings; don't change either source.
		value := after.value
		if m, ok := value.(map[string]any); ok && (f != nil || section == "harnesses") {
			value = cloneCatalogMap(m)
		}
		value = f.keep(v, before.value, value)
		if section == "harnesses" {
			value = keepHarnessInstructions(v, value)
		}
		d[name] = value
	}
	for _, section := range CatalogSections {
		d, _ := db[section].(map[string]any)
		if d == nil {
			d = map[string]any{}
		}
		p, _ := prev[section].(map[string]any)
		n, _ := now[section].(map[string]any)
		keys := unionKeys(p, n)
		if releases != nil {
			old, _ := releases.previous[section].(map[string]any)
			cur, _ := releases.current[section].(map[string]any)
			keys = append(keys, unionKeys(old, cur)...)
			slices.Sort(keys)
			keys = slices.Compact(keys)
		}
		_, prevOwns := prev[section]
		_, fileOwns := now[section]
		for _, name := range keys {
			merge(section, name, d, prevOwns, fileOwns)
		}
		if len(d) > 0 {
			db[section] = d
		}
	}
	for _, key := range CatalogSettings {
		merge("settings", key, db, false, false)
	}
	merged := maps.Clone(dbProjects)
	names := map[string]bool{}
	for name := range prevProjects {
		names[name] = true
	}
	for name := range fileProjects {
		names[name] = true
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		pv, inPrev := prevProjects[name]
		nv, inNow := fileProjects[name]
		same := inPrev == inNow && sameYAML(pv, string(nv))
		f := protected["projects/"+name]
		if same && f == nil {
			continue
		}
		if !same {
			changed = append(changed, "projects "+name)
		}
		if !inNow {
			dropped("projects/" + name)
			delete(merged, name)
			continue
		}
		if !same {
			merged[name] = string(nv)
		}
		if f != nil {
			var dbDoc, prevDoc, fileDoc any
			for _, x := range []struct {
				src string
				dst *any
			}{{dbProjects[name], &dbDoc}, {pv, &prevDoc}, {string(nv), &fileDoc}} {
				if err := yaml.Unmarshal([]byte(x.src), x.dst); err != nil {
					return "", nil, nil, fmt.Errorf("project %s: %w", name, err)
				}
			}
			if same {
				f.reconcile(dbDoc, prevDoc, fileDoc)
				continue
			}
			out, err := yaml.Marshal(f.keep(dbDoc, prevDoc, fileDoc))
			if err != nil {
				return "", nil, nil, err
			}
			merged[name] = string(out)
		}
	}
	if len(changed) == 0 {
		return dbCat, dbProjects, nil, nil
	}
	out, err := yaml.Marshal(db)
	return string(out), merged, changed, err
}

func cloneCatalogMap(m map[string]any) map[string]any {
	out := maps.Clone(m)
	for key, value := range m {
		if child, ok := value.(map[string]any); ok {
			out[key] = cloneCatalogMap(child)
		}
	}
	return out
}

func unionKeys(a, b map[string]any) []string {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	return slices.Sorted(maps.Keys(keys))
}

// sameJSON compares parsed YAML values (encoding/json sorts map keys).
func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func sameYAML(a, b string) bool {
	var x, y any
	yaml.Unmarshal([]byte(a), &x)
	yaml.Unmarshal([]byte(b), &y)
	return sameJSON(x, y)
}

func docList(m map[string]string) [][]byte {
	var out [][]byte
	for _, name := range slices.Sorted(maps.Keys(m)) {
		out = append(out, []byte(m[name]))
	}
	return out
}

// FilesError is why changes in the config files were not (all) applied, if
// they were not: an error at the last start, or fields where an applied
// improvement proposal stands against a later file change.
func (a *App) FilesError(ctx context.Context) string {
	v, _ := a.Store.GetKV(ctx, kvFilesError)
	var msgs []string
	if v != "" {
		msgs = append(msgs, v)
	}
	applied, _ := a.Store.ListKV(ctx, kvImpApplied)
	for _, k := range slices.Sorted(maps.Keys(applied)) {
		var f appliedFields
		if json.Unmarshal([]byte(applied[k]), &f) != nil {
			continue
		}
		for _, path := range f.Conflicts {
			msgs = append(msgs, fmt.Sprintf("%s: the config files changed %s, but an applied improvement also set it, and that value is in use; put the value you want in both", strings.TrimPrefix(k, kvImpApplied), strings.Join(path, ".")))
		}
	}
	return strings.Join(msgs, "\n")
}

// SeededAt is when the database took over the catalog and projects (unix ms),
// or 0 if unknown.
func (a *App) SeededAt(ctx context.Context) int64 {
	v, _ := a.Store.GetKV(ctx, kvSeededAt)
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

// ConfigEdit changes one catalog entry, catalog setting or project. Section is
// one of CatalogSections, "settings" (Name is one of CatalogSettings) or
// "projects". An empty YAML deletes the entry.
type ConfigEdit struct {
	Section string `json:"section"`
	Name    string `json:"name"`
	YAML    string `json:"yaml"`
}

// RunsAffectedError refuses a config edit that would fail active runs with
// configuration drift; repeat it with force to apply it anyway.
type RunsAffectedError struct{ Runs []string }

func (e *RunsAffectedError) Error() string {
	return fmt.Sprintf("this change would fail %d active run(s) with configuration drift: %s", len(e.Runs), strings.Join(e.Runs, ", "))
}

// EditConfig applies edits together: they are validated as a whole against
// the environment, stored, and published to every component at once. Unless
// forced, it refuses (*RunsAffectedError) when the change would fail active
// runs. The warnings name saved flows that the change breaks.
func (a *App) EditConfig(ctx context.Context, force bool, edits ...ConfigEdit) (warnings []string, err error) {
	return a.EditConfigWithMeta(ctx, force, "settings", "", "", edits...)
}

// EditConfigWithMeta applies config edits like EditConfig and records prompt
// revision markers whenever a preset prompt, harness instruction, project agent
// instruction, or planner guidance changes.
func (a *App) EditConfigWithMeta(ctx context.Context, force bool, author, note, proposalID string, edits ...ConfigEdit) (warnings []string, err error) {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	return a.editConfigLocked(ctx, a.Cfg.Current(), force, author, note, proposalID,
		func(next *config.Config, set map[string]string, del []string, revisions []*store.PromptRevision) error {
			return a.Store.WriteConfig(ctx, set, del, comparisonTargetsChanged(a.Cfg.Current(), next), revisions)
		}, edits...)
}

// editConfigLocked validates and commits edits to cur while configMu is held.
// commit must persist the config and hold changes before returning success.
func (a *App) editConfigLocked(ctx context.Context, cur *config.Config, force bool, author, note, proposalID string,
	commit func(next *config.Config, set map[string]string, del []string, revisions []*store.PromptRevision) error, edits ...ConfigEdit,
) ([]string, error) {
	catDoc, projDocs := cur.Docs()
	var cat map[string]any
	if err := yaml.Unmarshal(catDoc, &cat); err != nil {
		return nil, err
	}
	if cat == nil {
		cat = map[string]any{}
	}
	touched := map[string]bool{}
	for _, e := range edits {
		name := strings.TrimSpace(e.Name)
		if name == "" || strings.ContainsAny(name, " \t\n") {
			return nil, fmt.Errorf("%s: a name without spaces is required", e.Section)
		}
		var value any
		if strings.TrimSpace(e.YAML) != "" {
			if err := yaml.Unmarshal([]byte(e.YAML), &value); err != nil {
				return nil, fmt.Errorf("%s %s: %w", e.Section, name, err)
			}
			if _, ok := value.(map[string]any); !ok {
				return nil, fmt.Errorf("%s %s: expected a YAML mapping", e.Section, name)
			}
		}
		switch {
		case slices.Contains(CatalogSections, e.Section):
			section, _ := cat[e.Section].(map[string]any)
			if section == nil {
				section = map[string]any{}
				cat[e.Section] = section
			}
			if value == nil {
				if _, ok := section[name]; !ok {
					return nil, fmt.Errorf("%s %s does not exist", e.Section, name)
				}
				delete(section, name)
			} else {
				section[name] = value
			}
		case e.Section == "settings" && slices.Contains(CatalogSettings, name):
			if value == nil {
				delete(cat, name)
			} else {
				cat[name] = value
			}
		case e.Section == "projects":
			touched[name] = true
			if value == nil {
				if _, ok := projDocs[name]; !ok {
					return nil, fmt.Errorf("project %s does not exist", name)
				}
				delete(projDocs, name)
				continue
			}
			doc := value.(map[string]any)
			doc["apiVersion"], doc["kind"] = "ai-flow/v1alpha1", "Project"
			doc["metadata"] = map[string]any{"name": name}
			b, err := yaml.Marshal(doc)
			if err != nil {
				return nil, err
			}
			projDocs[name] = b
		default:
			return nil, fmt.Errorf("unknown config section %q", e.Section)
		}
	}
	cat["apiVersion"], cat["kind"] = "ai-flow/v1alpha1", "Catalog"
	newCat, err := yaml.Marshal(cat)
	if err != nil {
		return nil, err
	}
	var docs [][]byte
	for _, d := range projDocs {
		docs = append(docs, d)
	}
	next, err := cur.WithDocs(newCat, docs)
	if err != nil {
		return nil, err
	}
	if !force && a.Engine != nil {
		drifted, err := a.Engine.DriftedRuns(ctx, next)
		if err != nil {
			return nil, err
		}
		if len(drifted) > 0 {
			return nil, &RunsAffectedError{Runs: drifted}
		}
	}
	set := map[string]string{kvCatalog: string(newCat)}
	var del []string
	for name := range touched {
		if d, ok := projDocs[name]; ok {
			set[kvProject+name] = string(d)
		} else {
			del = append(del, kvProject+name)
		}
	}
	a.schedMu.Lock()
	defer a.schedMu.Unlock()
	delHolds, err := inactiveLimitHoldKeys(ctx, a.Store, next)
	if err != nil {
		return nil, err
	}
	del = append(del, delHolds...)
	if err := commit(next, set, del, promptRevisions(cur, next, author, note, proposalID)); err != nil {
		return nil, err
	}
	a.Cfg.Publish(next)
	warnings := a.brokenFlows(ctx, cur, next)
	a.Hub.Publish(hub.Event{Type: "config", ID: time.Now().Format(time.RFC3339Nano)})
	return warnings, nil
}

// brokenFlows lists saved flows (latest versions) that validated before the
// change and have errors after it.
func (a *App) brokenFlows(ctx context.Context, before, after *config.Config) []string {
	flows, err := a.Store.ListFlows(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, fv := range flows {
		f, err := flow.Parse([]byte(fv.YAML))
		if err != nil {
			continue
		}
		if resolve.HasErrors(resolve.Validate(resolve.Resolve(f, before), before)) {
			continue
		}
		issues := resolve.Validate(resolve.Resolve(f, after), after)
		if resolve.HasErrors(issues) {
			for _, i := range issues {
				if i.Severity == resolve.Error {
					out = append(out, fmt.Sprintf("flow %s: %s", fv.Name, i.String()))
					break
				}
			}
		}
	}
	return out
}

// comparisonTargetsChanged includes preset execution settings as they can
// supersede a pending prompt-only test of the same preset.
func comparisonTargetsChanged(before, after *config.Config) []string {
	var targets []string
	if before.Catalog.Planner != after.Catalog.Planner {
		targets = append(targets, TargetKey(TargetPlanner, "guidance"))
	}
	for name, old := range before.Catalog.Presets {
		next := after.Catalog.Presets[name]
		if old == nil || next == nil {
			if old != next {
				targets = append(targets, TargetKey(TargetPreset, name))
			}
			continue
		}
		// Description is discovery metadata, not part of the tested edit.
		oldNode, nextNode := old.Node, next.Node
		oldNode.Description, nextNode.Description = "", ""
		if !reflect.DeepEqual(oldNode, nextNode) || !slices.Equal(old.OptionalOutcomes, next.OptionalOutcomes) || old.MinSize != next.MinSize {
			targets = append(targets, TargetKey(TargetPreset, name))
		}
	}
	return targets
}
