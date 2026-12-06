package engine

import (
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
)

func TestSnapshotFingerprintWithoutModelCallCap(t *testing.T) {
	cfg := &config.Config{}
	cfg.Catalog.Models = map[string]*config.Model{
		"test": {Upstream: "test", Model: "test", LLM: &flow.LLMConfig{Limits: &flow.Limits{Tokens: 100, Turns: 5}}},
	}
	res := &resolve.Resolved{Nodes: map[string]*resolve.Node{
		"work": {Node: flow.Node{Type: flow.TypeAgent, LLM: &flow.LLMConfig{Model: "test"}}},
	}}
	// Fingerprints generated before model_calls was added, including the v1
	// dependency on the model's legacy limits block.
	for i, want := range []string{
		"081ddf690eff18f997b58463df731fff14bb1567b17b817006943817e0e4c47b",
		"7f36f08cde5f30182a984ec317db6a106c7ffd89b92014da86257934b49b555e",
	} {
		version := i + 1
		got, err := executionDependencies(res, cfg, version)
		if err != nil || got != want {
			t.Errorf("version %d fingerprint = %q, %v; want %q", version, got, err, want)
		}
	}
}
