package resolve

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/antigravity"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

func antigravityTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Env.LLM.Upstreams["antigravity"] = config.Upstream{Type: config.UpstreamAntigravity, AuthEnv: "ANTIGRAVITY_OAUTH_TOKEN"}
	cfg.Catalog.Models["gemini-4-neon-high"] = &config.Model{
		Upstream:       "antigravity",
		Model:          "gemini-4-neon-high",
		Size:           "frontier",
		ContextTokens:  400000,
		Reasoning:      true,
		ThinkingFormat: "reasoning_effort",
	}
	cfg.Projects["sandbox"].Spec.Allow.Models = append(cfg.Projects["sandbox"].Spec.Allow.Models, "gemini-*")
	return cfg
}

func TestAntigravityHarnessAutoSelectAndValidation(t *testing.T) {
	cfg := antigravityTestConfig(t)

	// Agent node picking an antigravity model without specifying harness auto-selects antigravity.
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: agy-auto, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: agent
      model: gemini-4-neon-high
      prompt: fix the bug
      outcomes: [done]
      next: {done: classify}
    classify:
      type: llm
      model: gemini-4-neon-high
      prompt: classify
      outcomes: [ok]
      next: {ok: $success}
`))
	if err != nil {
		t.Fatal(err)
	}
	r := Resolve(f, cfg)
	if r.Nodes["work"].Harness != "antigravity" {
		t.Fatalf("expected harness antigravity, got %q", r.Nodes["work"].Harness)
	}
	if issues := Validate(r, cfg); HasErrors(issues) {
		t.Fatalf("unexpected validation errors: %v", issues)
	}

	// Explicitly forcing pi on an antigravity model must fail validation.
	badPi, _ := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: bad-pi, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: agent
      harness: pi
      model: gemini-4-neon-high
      prompt: fix
      outcomes: [done]
      next: {done: $success}
`))
	if issues := Validate(Resolve(badPi, cfg), cfg); !HasErrors(issues) || !strings.Contains(issues[0].String(), `requires harness "antigravity"`) {
		t.Fatalf("expected harness mismatch error, got %v", issues)
	}

	// Forcing antigravity harness on an OpenAI/LiteLLM model must fail validation.
	badAgy, _ := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: bad-agy, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: agent
      harness: antigravity
      model: ` + cfg.Catalog.Planner.Model + `
      prompt: fix
      outcomes: [done]
      next: {done: $success}
`))
	if issues := Validate(Resolve(badAgy, cfg), cfg); !HasErrors(issues) || !strings.Contains(issues[0].String(), `requires a model on an antigravity upstream`) {
		t.Fatalf("expected upstream mismatch error, got %v", issues)
	}
}

func TestValidateEffectiveHarnessEffort(t *testing.T) {
	cfg := antigravityTestConfig(t)
	cache := selectionTestCache(t, "gemini-4-neon-high Gemini 4 Neon (High)")
	cfg.Env.LLM.Upstreams["test-proxy"] = config.Upstream{}
	cfg.Catalog.Models["gemini-4-neon-proxied"] = &config.Model{
		Upstream: "test-proxy", Model: "gemini-4-neon-high", Reasoning: true, ThinkingFormat: "reasoning_effort",
	}
	for _, tc := range []struct {
		name, model, harness, thinking string
		invalid                        bool
	}{
		{"supported_antigravity_pair", "gemini-4-neon-high", "antigravity", "high", false},
		{"unsupported_antigravity_effort", "gemini-4-neon-high", "antigravity", "xhigh", true},
		{"same_slug_and_effort_on_pi", "gemini-4-neon-proxied", "pi", "xhigh", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The selection is inherited, and the direct model selects its harness automatically.
			f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: harness-effort, project: sandbox}
spec:
  start: review
  defaults:
    model: ` + tc.model + `
    llm: {thinking: ` + tc.thinking + `}
  nodes:
    review:
      type: agent
      prompt: Review the result.
      outcomes: [ok]
      next: {ok: $success}
`))
			if err != nil {
				t.Fatal(err)
			}
			r := Resolve(f, cfg)
			n := r.Nodes["review"]
			if n.Harness != tc.harness || n.LLM.Model != tc.model || n.LLM.Thinking != tc.thinking {
				t.Fatalf("fixture resolved to harness=%q model=%q thinking=%q", n.Harness, n.LLM.Model, n.LLM.Thinking)
			}
			issues := append(Validate(r, cfg), ModelSelectionIssues(r, cfg, cache)...)
			if !tc.invalid {
				if HasErrors(issues) {
					t.Errorf("valid selection rejected: %v", issues)
				}
				return
			}
			for _, issue := range issues {
				if issue.Severity == Error && issue.Node == "review" && strings.Contains(issue.Message, tc.harness) &&
					strings.Contains(issue.Message, tc.model) && strings.Contains(issue.Message, tc.thinking) {
					return
				}
			}
			t.Errorf("want validation error identifying review, %s and %s/%s; got %v", tc.harness, tc.model, tc.thinking, issues)
		})
	}
}

func TestCustomModelsDoNotBypassBuiltInSelectionValidation(t *testing.T) {
	cfg := antigravityTestConfig(t)
	cache := selectionTestCache(t, "gemini-4-neon-high Neon (High)")
	cfg.Catalog.Models["gemini-test-alias"] = &config.Model{
		Upstream: "antigravity", Reasoning: true, ThinkingFormat: "reasoning_effort",
	}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: custom-selection, project: sandbox}
spec:
  start: review
  nodes:
    review:
      type: agent
      model: gemini-test-alias
      llm: {thinking: xhigh}
      prompt: Review the result.
      outcomes: [done]
      next: {done: $success}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, slug, settings string
		wantError            bool
	}{
		{"empty list, retired model", "gemini-retired", `customModels: []`, true},
		{"empty list, unsupported effort", "gemini-4-neon-high", `customModels: []`, true},
		{"unrelated entry, retired model", "gemini-retired", `customModels: [{modelId: custom-id}]`, true},
		{"unrelated entry, unsupported effort", "gemini-4-neon-high", `customModels: [{modelId: custom-id}]`, true},
		{"configured custom ID", "custom-id", `customModelsConfig: {customModels: {entry: {modelId: custom-id}}}`, false},
		{"configured custom label", "Custom Label", `customModelsConfig: {customModels: {entry: {label: Custom Label}}}`, false},
		{"unrelated configured model", "gemini-retired", `customModelsConfig: {customModels: {entry: {modelId: custom-id}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var settings map[string]any
			if err := yaml.Unmarshal([]byte(tc.settings), &settings); err != nil {
				t.Fatal(err)
			}
			h := cfg.Catalog.Harnesses["antigravity"]
			h.Settings = settings
			cfg.Catalog.Harnesses["antigravity"] = h
			cfg.Catalog.Models["gemini-test-alias"].Model = tc.slug
			r := Resolve(f, cfg)
			if issues := Validate(r, cfg); HasErrors(issues) {
				t.Fatalf("fixture failed static validation: %v", issues)
			}
			if issues := ModelSelectionIssues(r, cfg, cache); HasErrors(issues) != tc.wantError {
				t.Fatalf("want error=%v for %q, got %v", tc.wantError, tc.slug, issues)
			}
		})
	}
}

func TestAntigravityAgentAllowsPiFallback(t *testing.T) {
	cfg := antigravityTestConfig(t)
	proxy := cfg.Catalog.Planner.Model
	direct := "gemini-4-neon-high"
	for _, tc := range []struct {
		name, primary, fallbacks, wantError string
	}{
		{"direct to Pi", direct, proxy, ""},
		{"proxy to direct", proxy, direct, "cannot fall back from a proxied agent model"},
		{"direct after Pi handoff", direct, proxy + ", " + direct, "cannot fall back from a proxied agent model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: agy-fallback, project: sandbox}
spec:
  start: work
  nodes:
    work:
      type: agent
      model: ` + tc.primary + `
      prompt: do the work
      llm:
        fallbacks: [` + tc.fallbacks + `]
        on_limit:
          quota_exhausted: {action: fallback}
      outcomes: [done]
      next: {done: $success}
`))
			if err != nil {
				t.Fatal(err)
			}
			issues := Validate(Resolve(f, cfg), cfg)
			if tc.wantError == "" && HasErrors(issues) {
				t.Fatalf("unexpected validation errors: %v", issues)
			}
			if tc.wantError != "" && (!HasErrors(issues) || !strings.Contains(issues[0].String(), tc.wantError)) {
				t.Fatalf("expected %q, got %v", tc.wantError, issues)
			}
		})
	}
}

func selectionTestCache(t *testing.T, listing string) *antigravity.ModelCache {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\n[ \"$1\" = models ] || exit 1\ncat <<'MODELS'\n" + listing + "\nMODELS\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SELECTION_RESOLVE_AUTH", `{"token":"dummy"}`)
	cache := antigravity.NewModelCache()
	cache.Refresh(t.Context(), []antigravity.UpstreamProbe{{Name: "antigravity", Binary: bin, AuthEnv: "TEST_SELECTION_RESOLVE_AUTH"}}, nil)
	return cache
}

func TestValidateHarnessFallbackSelection(t *testing.T) {
	cfg := antigravityTestConfig(t)
	const direct = "gemini-4-neon-high"
	cfg.Catalog.Models["gemini-primary-alias"] = &config.Model{
		Upstream: "antigravity", Model: "gemini-other-max", Reasoning: true, ThinkingFormat: "reasoning_effort",
	}
	cfg.Catalog.Models["gemini-proxy-alias"] = &config.Model{
		Upstream: "home", Model: direct, Reasoning: true, ThinkingFormat: "reasoning_effort",
	}
	cfg.Catalog.Presets["selection-test"] = &config.Preset{Node: flow.Node{
		Type: flow.TypeAgent, Model: "gemini-primary-alias", Prompt: "Review the result.",
		LLM: &flow.LLMConfig{Thinking: "high"}, Outcomes: []string{"done"},
	}}
	cache := selectionTestCache(t, "gemini-other-max Other (Max)\n"+direct+" Neon (High)")
	cfg.Catalog.Models["gemini-no-effort"] = &config.Model{Upstream: "antigravity", Model: direct}
	for _, tc := range []struct {
		name, fallback string
		invalid        bool
	}{
		{"direct", direct, true},
		{"direct without an effort flag", "gemini-no-effort", false},
		{"pi handoff", "gemini-proxy-alias", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: harness-fallback, project: sandbox}
spec:
  start: review
  nodes:
    review:
      uses: preset/selection-test
      llm: {thinking: max, fallbacks: [` + tc.fallback + `]}
      next: {done: $success}
`))
			if err != nil {
				t.Fatal(err)
			}
			r := Resolve(f, cfg)
			if issues := Validate(r, cfg); HasErrors(issues) {
				t.Fatalf("fixture failed static validation: %v", issues)
			}
			issues := ModelSelectionIssues(r, cfg, cache)
			if !tc.invalid && len(issues) == 0 {
				return
			}
			if !tc.invalid || len(issues) != 1 || issues[0].Node != "review" || issues[0].Field != "llm.fallbacks" ||
				!strings.Contains(issues[0].Message, `harness "antigravity"`) || !strings.Contains(issues[0].Message, tc.fallback) ||
				!strings.Contains(issues[0].Message, `effort "max"`) {
				t.Fatalf("unexpected selection issues: %v", issues)
			}
		})
	}
}
