package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/store"
)

const (
	kvEmbeddedCatalog = "config/embedded/catalog"
	kvEmbeddedCopies  = "config/embedded/file-copies"
)

// The raw file and release baselines are independent. Remember which file
// entries were copies, even after the release changes or drops those entries.
// The digest ties that decision to the file value (including across restarts
// with older binaries that update the file baseline but not this metadata).
type releaseCatalogs struct {
	previous, current map[string]any
	copies            map[string][sha256.Size]byte
	nextCopies        map[string][sha256.Size]byte
}

func readReleaseCatalogs(ctx context.Context, st *store.Store, current string) (*releaseCatalogs, error) {
	if current == "" {
		return nil, nil
	}
	r := &releaseCatalogs{nextCopies: map[string][sha256.Size]byte{}}
	if err := yaml.Unmarshal([]byte(current), &r.current); err != nil {
		return nil, err
	}
	raw, err := st.GetKV(ctx, kvEmbeddedCatalog)
	if errors.Is(err, store.ErrNotFound) {
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read embedded catalog baseline: %w", err)
	}
	if err := config.ValidateEmbeddedCatalog(raw); err != nil {
		return nil, fmt.Errorf("decode embedded catalog baseline: %w", err)
	}
	if err := yaml.Unmarshal([]byte(raw), &r.previous); err != nil {
		return nil, fmt.Errorf("decode embedded catalog baseline: %w", err)
	}
	raw, err = st.GetKV(ctx, kvEmbeddedCopies)
	if err != nil {
		return nil, fmt.Errorf("read embedded catalog file copies: %w", err)
	}
	// Decode into slices first: JSON decoding into arrays silently truncates
	// long values and zero-fills short ones.
	var copies map[string][]byte
	if err := json.Unmarshal([]byte(raw), &copies); err != nil {
		return nil, fmt.Errorf("decode embedded catalog file copies: %w", err)
	}
	if copies == nil {
		return nil, fmt.Errorf("decode embedded catalog file copies: expected a mapping")
	}
	r.copies = make(map[string][sha256.Size]byte, len(copies))
	for key, digest := range copies {
		if len(digest) != sha256.Size {
			return nil, fmt.Errorf("decode embedded catalog file copies: invalid digest for %s", key)
		}
		r.copies[key] = [sha256.Size]byte(digest)
	}
	return r, nil
}

func (r *releaseCatalogs) save(set map[string]string, release string) {
	if r == nil {
		return
	}
	copies := make(map[string][]byte, len(r.nextCopies))
	for key, digest := range r.nextCopies {
		copies[key] = digest[:]
	}
	raw, _ := json.Marshal(copies)
	set[kvEmbeddedCatalog] = release
	set[kvEmbeddedCopies] = string(raw)
}

type catalogValue struct {
	value any
	set   bool
}

func catalogEntry(doc map[string]any, section, name string) catalogValue {
	if section != "settings" {
		doc, _ = doc[section].(map[string]any)
	}
	v, ok := doc[name]
	return catalogValue{v, ok}
}

func (v catalogValue) equal(w catalogValue) bool {
	return v.set == w.set && sameJSON(v.value, w.value)
}

func deploymentOwnedSection(section string) bool {
	switch section {
	case "models", "grants", "runtimes":
		return true
	}
	return false
}

func (r *releaseCatalogs) sources(section, name string, db, prev, file catalogValue, prevOwnsSection, fileOwnsSection bool) (before, after catalogValue, changed bool) {
	if r == nil {
		return prev, file, !prev.equal(file)
	}
	key := section + "/" + name
	oldDefault := catalogEntry(r.previous, section, name)
	newDefault := catalogEntry(r.current, section, name)
	if deploymentOwnedSection(section) {
		// When a deployment supplies its own models, grants, or runtimes
		// (even an explicit empty mapping), example entries shipped only in the
		// embedded catalog must not be injected; derive prior and current
		// ownership independently so taking or dropping ownership reconciles cleanly.
		if prevOwnsSection && !prev.set {
			oldDefault = catalogValue{}
		}
		if fileOwnsSection && !file.set {
			newDefault = catalogValue{}
		}
	}
	var prevCopy, fileCopy bool
	if prev.set {
		b, _ := json.Marshal(prev.value)
		prevCopy = r.copies[key] == sha256.Sum256(b)
		if r.previous == nil {
			// Legacy installs have no record of the binary's old defaults.
			// Only copies of the known default can be identified at adoption.
			prevCopy = prev.equal(newDefault)
		}
	}
	if file.set {
		if file.equal(prev) {
			fileCopy = prevCopy
		} else {
			fileCopy = file.equal(newDefault)
		}
		if fileCopy {
			b, _ := json.Marshal(file.value)
			r.nextCopies[key] = sha256.Sum256(b)
		}
	}
	before, after = prev, file
	if !prev.set || prevCopy {
		before = oldDefault
		if r.previous == nil && prevCopy {
			before = prev // legacy live value already based on this file
		}
	}
	if !file.set || fileCopy {
		after = newDefault
	}
	prevOverride, fileOverride := prev.set && !prevCopy, file.set && !fileCopy
	fileChanged := prevOverride != fileOverride || (fileOverride && !prev.equal(file))
	if fileChanged {
		return before, after, true
	}
	// A release change only replaces the old source value. Settings edits
	// (including deletion) remain in place when the deployment did not change.
	matches := db.equal(before)
	if !matches && section == "harnesses" {
		// An earlier merge may have preserved equivalent instructions byte for
		// byte for active snapshots. That is not a deliberate Settings edit.
		if m, ok := before.value.(map[string]any); ok {
			matches = db.equal(catalogValue{keepHarnessInstructions(db.value, maps.Clone(m)), true})
		}
	}
	return before, after, matches && !before.equal(after)
}

func seedConfig(files *config.Config, r *releaseCatalogs) (*config.Config, error) {
	if r == nil {
		return files, nil
	}
	// No live entries exist to reconcile. Classify file copies against this
	// release and take every effective source, without prior ownership.
	seed := &releaseCatalogs{current: r.current, nextCopies: r.nextCopies}
	file, projects := files.Docs()
	const empty = "kind: Catalog\n"
	merged, _, _, err := mergeFileChanges(string(file), nil, empty, nil, string(file), nil, nil, seed)
	if err != nil {
		return nil, err
	}
	return files.WithDocs([]byte(merged), slices.Collect(maps.Values(projects)))
}
