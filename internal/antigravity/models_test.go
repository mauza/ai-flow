package antigravity

import (
	"context"
	"errors"
	"testing"
)

func TestParseModelsStripsSpinnerAndReadsSlugs(t *testing.T) {
	raw := "\r⠋ Fetching available models...\r⠙ Fetching available models...\rgemini-4-neon-high             Gemini 4 Neon (High)\n" +
		"gemini-4-hydrogen-low          Gemini 4 Hydrogen (Low)\n" +
		"\x1b[32mclaude-opus-5-5-high\x1b[0m           Claude Opus 5.5 (High)\n" +
		"not-a-model\n"
	got := ParseModels(raw)
	for _, want := range []string{"gemini-4-neon-high", "gemini-4-hydrogen-low", "claude-opus-5-5-high"} {
		if !got[want] {
			t.Errorf("missing expected slug %q in %+v", want, got)
		}
	}
	if got["not-a-model"] || len(got) != 3 {
		t.Fatalf("unexpected parsed map: %+v", got)
	}
}

func TestModelCacheFlagsRetiredSlugAndFailsOpenOnError(t *testing.T) {
	c := NewModelCache()
	c.list = func(_ context.Context, _, _, _ string) (map[string]bool, error) {
		return nil, errors.New("offline")
	}
	c.Refresh(context.Background(), []UpstreamProbe{{Name: "antigravity"}}, map[string][]string{"antigravity": {"gemini-3.8-flash-low"}})
	if _, out := c.Unavailable("antigravity", "gemini-3.8-flash-low"); out {
		t.Fatal("failed preflight must fail open")
	}

	c.list = func(_ context.Context, _, _, _ string) (map[string]bool, error) {
		return map[string]bool{"gemini-4-neon-high": true}, nil
	}
	c.Refresh(context.Background(), []UpstreamProbe{{Name: "antigravity"}}, map[string][]string{"antigravity": {"gemini-3.8-flash-low", "gemini-4-neon-high"}})
	if reason, out := c.Unavailable("antigravity", "gemini-3.8-flash-low"); !out || reason == "" {
		t.Fatalf("retired slug should be unavailable, got out=%v reason=%q", out, reason)
	}
	if _, out := c.Unavailable("antigravity", "gemini-4-neon-high"); out {
		t.Fatal("offered slug should stay available")
	}
}

func TestModelCacheChecksAdvertisedEffortVariants(t *testing.T) {
	c := NewModelCache()
	c.models["first"] = map[string]bool{"model-a-low": true, "model-a-high": true, "model-b-max": true}
	c.models["second"] = map[string]bool{"model-a-xhigh": true}
	for _, tc := range []struct {
		upstream, slug, effort string
		unavailable            bool
	}{
		{"first", "model-a", "", false},
		{"first", "model-a", "low", false},
		{"first", "model-a-high", "low", false},
		{"first", "model-a-high", "xhigh", true},
		{"first", "model-a-xhigh", "", true},
		{"first", "model-b-max", "max", false},
		{"second", "model-a", "xhigh", false},
		{"second", "model-a", "low", true},
		{"unprobed", "model-a", "xhigh", false},
		{"first", "gemini-api://some-model", "xhigh", false},
	} {
		if reason, out := c.SelectionUnavailable(tc.upstream, tc.slug, tc.effort); out != tc.unavailable || (out && reason == "") {
			t.Errorf("%s %s/%s: unavailable=%v (%s), want %v", tc.upstream, tc.slug, tc.effort, out, reason, tc.unavailable)
		}
	}
}
