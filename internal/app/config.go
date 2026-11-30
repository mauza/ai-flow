package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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

// The catalog and projects live in the database (kv) once the server has
// started: the first start seeds them from the config files, and the UI edits
// them from then on. The environment always comes from the files.
//
// The config files still matter after that: a release bumps runtime images
// there, and sync-catalog brings in new presets. So the files as last read are
// kept too, and on each start every entry the files changed since then (a
// model, preset, runtime, harness, grant, skill, planner setting or project)
// replaces the database's version of that entry. Entries the files did not
// change keep their UI edits.
//
// The catalog shipped inside the binary (deploy/config/catalog.yaml) is a base
// layer under the files, tracked the same way: an entry that changed in it
// since the last start replaces the database's entry, unless the files changed
// the same entry too, and then the files win. A deployment keeps its
// deliberate differences (models, grants, planner settings) in its files: an
// entry the files define with content that differs from the embedded version
// last applied is the files' own, and embedded changes to it do not apply. An
// entry the files carry as a verbatim copy of the embedded one (however stale)
// or do not define takes the embedded change.
const (
	kvCatalog      = "config/catalog"
	kvProject      = "config/project/"
	kvSeededAt     = "config/seeded_at"
	kvFilesCatalog = "config/files/catalog"
	kvFilesProject = "config/files/project/"
	kvFilesError   = "config/files/error"
	kvBaseCatalog  = "config/files/base"
	kvVerbatim     = "config/files/verbatim"
	kvImpApplied   = "improvement/applied/"
)

// CatalogSections are the catalog's named collections the UI edits entry by entry.
var CatalogSections = []string{"models", "presets", "templates", "runtimes", "harnesses", "grants", "skills"}

// CatalogSettings are the catalog's single-value settings.
var CatalogSettings = []string{"planner", "defaults", "improvement"}

// StoredConfig says how LoadStoredConfig arrived at the config it returned.
type StoredConfig struct {
	Seeded    bool     // first start: the database was filled from the files
	FromFiles []string // entries the files changed since the last start, now in the database
	Protected []string // fields of applied improvement proposals kept over a file change to the same field
	Error     string   // the file changes could not be applied; the database version is served
}

// LoadStoredConfig returns the config to serve: the files' environment with
// the catalog and projects stored in the database, after taking in what
// changed in the files since the last start.
func LoadStoredConfig(ctx context.Context, st *store.Store, files *config.Config) (*config.Config, *StoredConfig, error) {
	return LoadStoredConfigWithBase(ctx, st, files, nil)
}

// LoadStoredConfigWithBase is LoadStoredConfig with a base catalog document
// (the one shipped with the binary) under the files. It must stand alone: no
// prompt_file or skill path. The first start that sees a base only records it,
// so an existing deployment's entries are not replaced by it at once.
func LoadStoredConfigWithBase(ctx context.Context, st *store.Store, files *config.Config, base []byte) (*config.Config, *StoredConfig, error) {
	fileCat, fileProjects := files.Docs()
	baseline := map[string]string{kvFilesCatalog: string(fileCat)}
	if base != nil {
		baseline[kvBaseCatalog] = string(base)
		_, _, verbatim, err := layerCatalogs(string(base), string(fileCat), string(base), string(fileCat), nil)
		if err != nil {
			return nil, nil, err
		}
		baseline[kvVerbatim] = verbatim.json()
	}
	for name, d := range fileProjects {
		baseline[kvFilesProject+name] = string(d)
	}
	if _, err := st.GetKV(ctx, kvRevisionsSince); errors.Is(err, store.ErrNotFound) {
		if err := st.SetKV(ctx, kvRevisionsSince, strconv.FormatInt(store.Now(), 10)); err != nil {
			return nil, nil, err
		}
	} else if err != nil {
		return nil, nil, err
	}
	cat, err := st.GetKV(ctx, kvCatalog)
	if errors.Is(err, store.ErrNotFound) {
		seed, out := string(fileCat), files
		report := &StoredConfig{Seeded: true}
		if base != nil {
			layered, _, _, err := layerCatalogs(string(base), string(fileCat), string(base), string(fileCat), nil)
			if err == nil {
				out, err = files.WithDocs([]byte(layered), slices.Collect(maps.Values(fileProjects)))
			}
			if err != nil {
				report.Error = fmt.Sprintf("the catalog shipped with the binary was not applied: %v", err)
				out = files
				delete(baseline, kvBaseCatalog)
				delete(baseline, kvVerbatim)
			} else {
				seed = layered
			}
		}
		set := map[string]string{kvCatalog: seed, kvSeededAt: strconv.FormatInt(store.Now(), 10)}
		for name, d := range fileProjects {
			set[kvProject+name] = string(d)
		}
		maps.Copy(set, baseline)
		if report.Error != "" {
			set[kvFilesError] = report.Error
		}
		if err := st.WriteKV(ctx, set, nil); err != nil {
			return nil, nil, err
		}
		if out != files {
			files.Publish(out)
		}
		return out, report, nil
	}
	if err != nil {
		return nil, nil, err
	}
	projects, err := st.ListKV(ctx, kvProject)
	if err != nil {
		return nil, nil, err
	}
	dbProjects := map[string]string{}
	for k, v := range projects {
		dbProjects[strings.TrimPrefix(k, kvProject)] = v
	}
	report := &StoredConfig{}
	prevDocs, prevProjectDocs := cat, dbProjects
	prevCat, err := st.GetKV(ctx, kvFilesCatalog)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// No record of the files yet: start tracking them from here.
		if err := st.WriteKV(ctx, baseline, nil); err != nil {
			return nil, nil, err
		}
	case err != nil:
		return nil, nil, err
	default:
		prevProjects, err := st.ListKV(ctx, kvFilesProject)
		if err != nil {
			return nil, nil, err
		}
		prev := map[string]string{}
		for k, v := range prevProjects {
			prev[strings.TrimPrefix(k, kvFilesProject)] = v
		}
		appliedKV, _ := st.ListKV(ctx, kvImpApplied)
		protected := map[string]*appliedFields{}
		for k, raw := range appliedKV {
			var f appliedFields
			if err := json.Unmarshal([]byte(raw), &f); err != nil {
				return nil, nil, fmt.Errorf("applied improvement %s: %w", k, err)
			}
			protected[strings.TrimPrefix(k, kvImpApplied)] = &f
		}
		prevLayer, nowLayer := prevCat, string(fileCat)
		var verbatim verbatimSet
		if base != nil {
			prevBase, err := st.GetKV(ctx, kvBaseCatalog)
			if errors.Is(err, store.ErrNotFound) {
				prevBase = string(base) // first start with a base: record it, apply nothing from it
			} else if err != nil {
				return nil, nil, err
			}
			var prevVerbatim verbatimSet
			if raw, err := st.GetKV(ctx, kvVerbatim); err == nil {
				json.Unmarshal([]byte(raw), &prevVerbatim)
			}
			prevLayer, nowLayer, verbatim, err = layerCatalogs(prevBase, prevCat, string(base), nowLayer, prevVerbatim)
			if err != nil {
				return nil, nil, err
			}
		}
		merged, mergedProjects, changed, err := mergeFileChanges(cat, dbProjects, prevLayer, prev, nowLayer, fileProjects, protected)
		if err == nil && len(changed) > 0 {
			_, err = files.WithDocs([]byte(merged), docList(mergedProjects))
		}
		if err != nil {
			// Keep serving the database version, and retry on the next start.
			report.Error = fmt.Sprintf("changes in the config files (%s) were not applied: %v", strings.Join(changed, ", "), err)
			st.SetKV(ctx, kvFilesError, report.Error)
			break
		}
		set := maps.Clone(baseline)
		if base != nil {
			set[kvVerbatim] = verbatim.json()
		}
		var del []string
		for _, k := range slices.Sorted(maps.Keys(protected)) {
			f := protected[k]
			if len(f.Fields) == 0 {
				del = append(del, kvImpApplied+k) // the files caught up
				continue
			}
			for _, path := range f.Conflicts {
				report.Protected = append(report.Protected, k+" "+strings.Join(path, "."))
			}
			set[kvImpApplied+k] = f.json()
		}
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
			cat, dbProjects = merged, mergedProjects
			report.FromFiles = changed
		}
		for name := range prev {
			if _, ok := fileProjects[name]; !ok {
				del = append(del, kvFilesProject+name)
			}
		}
		del = append(del, kvFilesError)
		if err := st.WriteKV(ctx, set, del); err != nil {
			return nil, nil, err
		}
	}
	next, err := files.WithDocs([]byte(cat), docList(dbProjects))
	if err != nil {
		return nil, nil, fmt.Errorf("stored catalog and projects (edit them in the UI or clear the config/ keys to reseed from files): %w", err)
	}
	if len(report.FromFiles) > 0 {
		if before, err := files.WithDocs([]byte(prevDocs), docList(prevProjectDocs)); err != nil {
			slog.Warn("prompt revisions of config file changes not recorded", "err", err)
		} else {
			recordPromptRevisions(ctx, st, before, next, "config files", "", "")
		}
	}
	files.Publish(next)
	return next, report, nil
}

func docMap(doc string) (map[string]any, error) {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(doc), &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// verbatimSet names the entries ("presets/name", "planner") the files carry as
// a copy of the embedded entry, kept across starts: once the base moves on, a
// copy that was verbatim stays a stale copy, not an override.
type verbatimSet map[string]bool

func (v verbatimSet) json() string {
	b, _ := json.Marshal(slices.Sorted(maps.Keys(v)))
	return string(b)
}

func (v *verbatimSet) UnmarshalJSON(b []byte) error {
	var names []string
	if err := json.Unmarshal(b, &names); err != nil {
		return err
	}
	*v = verbatimSet{}
	for _, n := range names {
		(*v)[n] = true
	}
	return nil
}

// layerCatalogs returns the file layer (base catalog under the files' catalog)
// before and after a start, for mergeFileChanges, and the entries the files
// carry verbatim. Per entry: if the files changed it, the files' version; else
// if the base changed it, the base's, unless the files define it with content
// that was never the base's (a deliberate override), in which case it stays the
// files'; otherwise it is unchanged. Before, the files' entry wins.
func layerCatalogs(prevBase, prevFiles, base, files string, prevVerbatim verbatimSet) (string, string, verbatimSet, error) {
	var m [4]map[string]any
	for i, doc := range []string{prevBase, prevFiles, base, files} {
		var err error
		if m[i], err = docMap(doc); err != nil {
			return "", "", nil, err
		}
	}
	verbatim := verbatimSet{}
	pb, pf, nb, nf := m[0], m[1], m[2], m[3]
	prev, now := map[string]any{}, map[string]any{}
	for k, v := range nf {
		if !slices.Contains(CatalogSections, k) && !slices.Contains(CatalogSettings, k) {
			prev[k], now[k] = v, v
		}
	}
	entry := func(doc map[string]any, section, name string) (any, bool) {
		if section == "" {
			v, ok := doc[name]
			return v, ok
		}
		s, _ := doc[section].(map[string]any)
		v, ok := s[name]
		return v, ok
	}
	put := func(out map[string]any, section, name string, v any) {
		if section == "" {
			out[name] = v
			return
		}
		s, _ := out[section].(map[string]any)
		if s == nil {
			s = map[string]any{}
			out[section] = s
		}
		s[name] = v
	}
	slot := func(section, name string) {
		vpb, ipb := entry(pb, section, name)
		vpf, ipf := entry(pf, section, name)
		vnb, inb := entry(nb, section, name)
		vnf, inf := entry(nf, section, name)
		pv, ip := vpb, ipb
		if ipf {
			pv, ip = vpf, true
		}
		key := section + "/" + name
		if section == "" {
			key = name
		}
		filesChanged := ipf != inf || !sameJSON(vpf, vnf)
		nv, in := pv, ip
		switch {
		case filesChanged:
			nv, in = vnf, inf
		case ipb != inb || !sameJSON(vpb, vnb):
			// A files entry that is not a copy of the base as last applied is an override.
			override := ipf && !(ipb && sameJSON(vpf, vpb)) && !prevVerbatim[key]
			if !override {
				nv, in = vnb, inb
			}
		}
		if inf && inb && sameJSON(vnf, vnb) || inf && !filesChanged && prevVerbatim[key] {
			verbatim[key] = true
		}
		if ip {
			put(prev, section, name, pv)
		}
		if in {
			put(now, section, name, nv)
		}
	}
	for _, section := range CatalogSections {
		var names []string
		for _, d := range m {
			s, _ := d[section].(map[string]any)
			names = append(names, slices.Collect(maps.Keys(s))...)
		}
		for _, name := range slices.Compact(slices.Sorted(slices.Values(names))) {
			slot(section, name)
		}
	}
	for _, key := range CatalogSettings {
		slot("", key)
	}
	p, err := yaml.Marshal(prev)
	if err != nil {
		return "", "", nil, err
	}
	n, err := yaml.Marshal(now)
	return string(p), string(n), verbatim, err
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

// keep carries the applied fields of the database's entry over to the files'
// changed one, so only they resist the files. Fields the files now agree on
// stop being marked; fields the files changed differently become conflicts.
func (f *appliedFields) keep(db, prev, file any) any {
	next, ok := file.(map[string]any)
	if f == nil || !ok {
		return file
	}
	var left [][]string
	for _, path := range f.Fields {
		dv, fv := getField(db, path), getField(next, path)
		f.Conflicts = slices.DeleteFunc(f.Conflicts, func(c []string) bool { return slices.Equal(c, path) })
		if sameJSON(dv, fv) {
			continue
		}
		if !sameJSON(fv, getField(prev, path)) {
			f.Conflicts = append(f.Conflicts, path)
		}
		setField(next, path, dv)
		left = append(left, path)
	}
	f.Fields = left
	return next
}

// mergeFileChanges applies to the database's documents every entry the files
// changed between prev and now, except the protected fields (by
// "section/name"). It returns the merged documents and the changed entries
// ("models gpt-6-luna", "projects web-games").
func mergeFileChanges(dbCat string, dbProjects map[string]string, prevCat string, prevProjects map[string]string, fileCat string, fileProjects map[string][]byte, protected map[string]*appliedFields) (string, map[string]string, []string, error) {
	var db, prev, now map[string]any
	for _, x := range []struct {
		src string
		dst *map[string]any
	}{{dbCat, &db}, {prevCat, &prev}, {fileCat, &now}} {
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
	for _, section := range CatalogSections {
		d, _ := db[section].(map[string]any)
		if d == nil {
			d = map[string]any{}
		}
		p, _ := prev[section].(map[string]any)
		n, _ := now[section].(map[string]any)
		for _, name := range unionKeys(p, n) {
			pv, inPrev := p[name]
			nv, inNow := n[name]
			if inPrev == inNow && sameJSON(pv, nv) {
				continue
			}
			changed = append(changed, section+" "+name)
			if inNow {
				d[name] = protected[section+"/"+name].keep(d[name], pv, nv)
			} else {
				dropped(section + "/" + name)
				delete(d, name)
			}
		}
		if len(d) > 0 {
			db[section] = d
		}
	}
	for _, key := range CatalogSettings {
		pv, inPrev := prev[key]
		nv, inNow := now[key]
		if inPrev == inNow && sameJSON(pv, nv) {
			continue
		}
		changed = append(changed, "settings "+key)
		if inNow {
			db[key] = protected["settings/"+key].keep(db[key], pv, nv)
		} else {
			dropped("settings/" + key)
			delete(db, key)
		}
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
		if inPrev == inNow && sameYAML(pv, string(nv)) {
			continue
		}
		changed = append(changed, "projects "+name)
		if !inNow {
			dropped("projects/" + name)
			delete(merged, name)
			continue
		}
		merged[name] = string(nv)
		if f := protected["projects/"+name]; f != nil {
			var dbDoc, prevDoc, fileDoc any
			for _, x := range []struct {
				src string
				dst *any
			}{{dbProjects[name], &dbDoc}, {pv, &prevDoc}, {string(nv), &fileDoc}} {
				if err := yaml.Unmarshal([]byte(x.src), x.dst); err != nil {
					return "", nil, nil, fmt.Errorf("project %s: %w", name, err)
				}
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
	cur := a.Cfg.Current()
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
	if err := a.Store.WriteKV(ctx, set, del); err != nil {
		return nil, err
	}
	warnings = a.brokenFlows(ctx, cur, next)
	a.Cfg.Publish(next)
	recordPromptRevisions(ctx, a.Store, cur, next, author, note, proposalID)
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
