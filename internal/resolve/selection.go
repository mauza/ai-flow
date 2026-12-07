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
				if isConfiguredCustomModel(cfg.Catalog.Harnesses[harness].Settings, m.Model) {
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

// The account listing does not include custom models defined in the agent's
// settings.json. Only exempt a slug that names one of those entries.
func isConfiguredCustomModel(settings map[string]any, slug string) bool {
	if slug == "" {
		return false
	}
	custom, _ := settings["customModelsConfig"].(map[string]any)
	entries, _ := custom["customModels"].(map[string]any)
	for _, value := range entries {
		entry, _ := value.(map[string]any)
		if entry["modelId"] == slug || entry["label"] == slug {
			return true
		}
	}
	return false
}
