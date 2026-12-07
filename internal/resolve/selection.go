package resolve

import (
	"fmt"

	"github.com/mauza/ai-flow/internal/antigravity"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

// ModelSelectionIssues validates resolved bindings against the harness's
// discovered capabilities, without probing on the validation path. Run this
// alongside Validate, which checks catalog membership and harness routing.
func ModelSelectionIssues(r *Resolved, cfg *config.Config, models *antigravity.ModelCache) []Issue {
	if models == nil {
		return nil
	}
	var issues []Issue
	for _, id := range r.Order {
		n := r.Nodes[id]
		if n.Type != flow.TypeAgent && n.Type != flow.TypeLLM {
			continue
		}
		harness := n.Harness
		if n.Type == flow.TypeLLM {
			// Structured calls on an Antigravity upstream use the broker's CLI adapter.
			harness = "antigravity"
		}
		for i, name := range append([]string{n.LLM.Model}, n.LLM.Fallbacks...) {
			m := cfg.Catalog.Models[name]
			if m == nil {
				continue // Validate reports unknown models.
			}
			direct := cfg.Env.LLM.Upstreams[m.Upstream].IsAntigravity()
			if n.Type == flow.TypeAgent && i > 0 && harness == "antigravity" && !direct {
				harness = "pi" // Direct-to-proxy handoff stays on pi.
			}
			if harness != "antigravity" || !direct {
				continue
			}
			effort := ""
			if n.Type == flow.TypeAgent {
				// The listing does not include models supplied by agent settings.
				if cfg.Catalog.Harnesses[harness].Settings["customModels"] != nil {
					continue
				}
				effort = antigravity.AgentEffort(n.LLM.Thinking, m.Reasoning, m.ThinkingFormat)
			}
			if reason, unavailable := models.SelectionUnavailable(m.Upstream, m.Model, effort); unavailable {
				field := "model"
				if i > 0 {
					field = "llm.fallbacks"
				}
				issues = append(issues, Issue{Severity: Error, Node: id, Field: field,
					Message: fmt.Sprintf("harness %q cannot use model %q (slug %q) with effort %q: %s", harness, name, m.Model, effort, reason)})
			}
		}
	}
	return issues
}
