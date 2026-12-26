package config_test

import (
	"testing"

	"github.com/mauza/ai-flow/deploy/config"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
)

func TestEmbeddedScheduledAuditTraceDispatchLimits(t *testing.T) {
	files, err := config.LoadWithEmbeddedCatalog(releasecatalog.YAML(), "../../deploy/config/environment.yaml")
	if err != nil {
		t.Fatalf("load embedded catalog: %v", err)
	}
	cfg, err := files.WithDocs([]byte(files.EmbeddedCatalogYAML()), nil)
	if err != nil {
		t.Fatalf("apply embedded catalog: %v", err)
	}

	// The self-audit schedule in docs/LOOPS.md requests continuous-audit.
	// Use the same invocation and expanded step ID as TestScheduledAuditLimitWiring.
	const templateName = "continuous-audit"
	const traceID = "sweep_audit"
	if cfg.Catalog.Templates[templateName] == nil {
		t.Fatalf("missing scheduled audit template %s", templateName)
	}
	f := &flow.Flow{
		APIVersion: flow.APIVersion, Kind: flow.Kind,
		Metadata: flow.Metadata{Name: "audit"},
		Spec: flow.Spec{Start: "sweep", Nodes: map[string]*flow.Node{
			"sweep": {
				Uses:  "template/" + templateName,
				Model: cfg.Catalog.Planner.Model,
				Next:  map[string]string{"created": flow.Success, "clean": flow.Success},
			},
		}},
	}
	step := resolve.Resolve(f, cfg).Nodes[traceID]
	if step == nil {
		t.Fatalf("%s: missing resolved trace step %s", templateName, traceID)
	}
	var limits flow.Limits
	if step.LLM != nil && step.LLM.Limits != nil {
		limits = *step.LLM.Limits
	}
	for _, limit := range limits.DispatchLimits() {
		if limit.Value == nil || *limit.Value <= 0 {
			t.Errorf("%s/%s: resolved llm.limits.%s must be positive", templateName, traceID, limit.Name)
		}
	}
}
