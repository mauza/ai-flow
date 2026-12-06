package resolve

import (
	"testing"

	"github.com/mauza/ai-flow/internal/flow"
)

func TestModelLimitsBeatCatalogDefaultsPerField(t *testing.T) {
	cfg := loadCfg(t)
	model := cfg.Catalog.Planner.Model
	cfg.Catalog.Defaults.LLM.Limits = &flow.Limits{Tokens: 500000, Turns: 80, ModelCalls: new(30)}
	cfg.Catalog.Models[model].LLM = &flow.LLMConfig{Limits: &flow.Limits{Tokens: 3000000, ModelCalls: new(20)}}
	f, err := flow.Parse([]byte(`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: { name: m, project: sandbox }
spec:
  start: a
  nodes:
    a: { type: agent, model: ` + model + `, prompt: x, outcomes: [done], next: { done: b } }
    b: { type: agent, model: ` + model + `, prompt: x, llm: { limits: { tokens: 1000, model_calls: 5 } }, outcomes: [done], next: { done: c } }
    c: { type: agent, model: ` + model + `, prompt: x, llm: { limits: { tokens: 1000 } }, outcomes: [done], next: { done: $success } }
`))
	if err != nil {
		t.Fatal(err)
	}
	r := Resolve(f, cfg)
	for _, tc := range []struct {
		id            string
		tokens, calls int
	}{{"a", 3000000, 20}, {"b", 1000, 5}, {"c", 1000, 20}} {
		if l := r.Nodes[tc.id].LLM.Limits; l.Tokens != tc.tokens || l.Turns != 80 || l.ModelCalls == nil || *l.ModelCalls != tc.calls {
			t.Errorf("node %s: expected tokens=%d, turns=80, model_calls=%d; got %+v", tc.id, tc.tokens, tc.calls, l)
		}
	}
	// Resolving must not write inherited limits into the source flow or
	// share its model-call cap with the catalog or another resolved node.
	if l := f.Spec.Nodes["c"].LLM.Limits; l.Turns != 0 || l.ModelCalls != nil {
		t.Errorf("source flow mutated: %+v", l)
	}
	if r.Nodes["a"].LLM.Limits.ModelCalls == r.Nodes["c"].LLM.Limits.ModelCalls ||
		r.Nodes["c"].LLM.Limits.ModelCalls == cfg.Catalog.Models[model].LLM.Limits.ModelCalls {
		t.Error("resolved model-call caps share storage")
	}
	if l := cfg.Catalog.Models[model].LLM.Limits; l.Turns != 0 || l.Tokens != 3000000 {
		t.Errorf("model config mutated: %+v", l)
	}
	if l := cfg.Catalog.Defaults.LLM.Limits; l.Tokens != 500000 || l.Turns != 80 {
		t.Errorf("defaults mutated: %+v", l)
	}
}
