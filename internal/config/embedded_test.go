package config

import (
	"strings"
	"testing"
)

func TestEmbeddedCatalogValidation(t *testing.T) {
	for _, tc := range []struct{ name, doc, want string }{
		{"missing", "# no catalog", "expected one Catalog document"},
		{"wrong-kind", "kind: Environment", "expected kind Catalog"},
		{"multiple-docs", "kind: Catalog\n---\nkind: Catalog", "expected one Catalog document"},
		{"wrong-type", "kind: Catalog\npresets: [not-a-map]", "presets"},
		{"wrong-scalar", "kind: Catalog\npresets: {ship: {prompt: 42}}", "prompt"},
		{"unknown-field", "kind: Catalog\npresets: {ship: {promt: typo}}", "promt"},
		{"duplicate-key", "kind: Catalog\npresets: {}\npresets: {}", "presets"},
		{"null-entry", "kind: Catalog\nmodels: {main: null}", "model main: entry is empty"},
		{"bad-reference", "kind: Catalog\nplanner: {model: missing}", "planner.model: unknown model"},
		{"bad-template", "kind: Catalog\ntemplates: {ship: {start: missing}}", "template ship: start and nodes are required"},
		{"external-prompt", "kind: Catalog\npresets: {ship: {prompt_file: prompt.md}}", "prompt_file"},
		{"external-skill", "kind: Catalog\nskills: {ship: {path: skill}}", "path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The release error must be surfaced before trying to load site files.
			cfg, err := LoadWithEmbeddedCatalog(tc.doc, "no-such-config-file")
			if cfg != nil || err == nil || !strings.HasPrefix(err.Error(), "embedded catalog: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want embedded catalog error about %q, got %v", tc.want, err)
			}
		})
	}
}
