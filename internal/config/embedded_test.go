package config

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/deploy/config"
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

func TestEmbeddedContinuousAuditDispatchLimits(t *testing.T) {
	// Load the environment without a deployment catalog that could mask the release defaults.
	files, err := LoadWithEmbeddedCatalog(releasecatalog.YAML(), "../../deploy/config/environment.yaml")
	if err != nil {
		t.Fatalf("load embedded catalog: %v", err)
	}
	cfg, err := files.WithDocs([]byte(files.EmbeddedCatalogYAML()), nil)
	if err != nil {
		t.Fatalf("apply embedded catalog: %v", err)
	}

	tpl := cfg.Catalog.Templates["continuous-audit"]
	if tpl == nil {
		t.Fatal("missing template continuous-audit")
	}
	step := tpl.Nodes["audit"]
	if step == nil {
		t.Fatal("missing step continuous-audit/audit")
	}
	if step.LLM == nil || step.LLM.Limits == nil || step.LLM.Limits.ModelCalls == nil || *step.LLM.Limits.ModelCalls <= 0 {
		t.Error("continuous-audit/audit: llm.limits.model_calls must be positive")
	}
	if step.LLM == nil || step.LLM.Limits == nil || step.LLM.Limits.InputTokens == nil || *step.LLM.Limits.InputTokens <= 0 {
		t.Error("continuous-audit/audit: llm.limits.input_tokens must be positive")
	}
}
