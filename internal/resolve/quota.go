package resolve

import (
	"fmt"
	"slices"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

// CheckUpstreamQuota reports a known exhaustion and its reset time. Unknown
// quota is not a hold.
type CheckUpstreamQuota func(upstream string) (time.Time, bool)

// CheckModelAvailable reports when a configured catalog model is unavailable
// (for example, retired from `agy models`) along with a short reason.
type CheckModelAvailable func(name string) (reason string, unavailable bool)

// ModelAvailabilityIssues checks every model reference in a planner candidate
// against live provider model availability.
func ModelAvailabilityIssues(r *Resolved, cfg *config.Config, check CheckModelAvailable) []Issue {
	if check == nil {
		return nil
	}
	var issues []Issue
	for _, id := range r.Order {
		n := r.Nodes[id]
		if n.Type != flow.TypeAgent && n.Type != flow.TypeLLM {
			continue
		}
		for i, name := range append([]string{n.LLM.Model}, n.LLM.Fallbacks...) {
			if reason, out := check(name); out {
				field := "model"
				if i > 0 {
					field = "llm.fallbacks"
				}
				issues = append(issues, Issue{
					Severity: Error,
					Node:     id,
					Field:    field,
					Message:  fmt.Sprintf("resolved model %q is unavailable (%s); choose an available model", name, reason),
				})
			}
		}
	}
	return issues
}

// ModelQuotaIssues checks every model reference in a planner candidate, even
// fallbacks it may not use. Keep the feedback tied to the resolved node.
func ModelQuotaIssues(r *Resolved, cfg *config.Config, check CheckUpstreamQuota) []Issue {
	if check == nil {
		return nil
	}
	var issues []Issue
	for _, id := range r.Order {
		n := r.Nodes[id]
		if n.Type != flow.TypeAgent && n.Type != flow.TypeLLM {
			continue
		}
		for i, name := range append([]string{n.LLM.Model}, n.LLM.Fallbacks...) {
			if issue, held := modelQuotaIssue(cfg, check, id, name, i > 0); held {
				issues = append(issues, issue)
			}
		}
	}
	return issues
}

// AdmitModels checks the starting model of each model node after static
// validation. It only changes the run's resolved nodes, retaining the limit
// policy and the remaining fallback chain for use at runtime. changed reports
// whether a fallback was selected; callers discard the changes on any hold.
func AdmitModels(r *Resolved, cfg *config.Config, check CheckUpstreamQuota) (issues []Issue, changed bool) {
	if check == nil {
		return nil, false
	}
	for _, id := range r.Order {
		n := r.Nodes[id]
		if n.Type != flow.TypeAgent && n.Type != flow.TypeLLM {
			continue
		}
		primary, held := modelQuotaIssue(cfg, check, id, n.LLM.Model, false)
		if !held {
			continue
		}
		blocked := []Issue{primary}
		// Do not send a known-failing call just to enter a retry/wait chain.
		if ol := n.LLM.OnLimit[flow.LimitQuotaExhausted]; ol != nil &&
			(ol.Action == flow.ActFallback || ((ol.Action == flow.ActWait || ol.Action == flow.ActRetry) && ol.Then == flow.ActFallback)) {
			for i, name := range n.LLM.Fallbacks {
				if issue, held := modelQuotaIssue(cfg, check, id, name, true); held {
					blocked = append(blocked, issue)
					continue
				}
				// Static validation already checked the fallback chain and the
				// pi harness required by the runner's direct-to-proxy handoff.
				if n.UsesPiFallback(cfg) && !cfg.Env.LLM.Upstreams[cfg.Catalog.Models[name].Upstream].IsAntigravity() {
					n.Harness = "pi"
				}
				if cfg.Catalog.Models[n.LLM.Model].ThinkingFormat != cfg.Catalog.Models[name].ThinkingFormat {
					n.LLM.Thinking = ""
				}
				n.Model, n.LLM.Model = name, name
				n.LLM.Fallbacks = slices.Clone(n.LLM.Fallbacks[i+1:])
				changed = true
				blocked = nil
				break
			}
		}
		issues = append(issues, blocked...)
	}
	return issues, changed
}

func modelQuotaIssue(cfg *config.Config, check CheckUpstreamQuota, node, name string, fallback bool) (Issue, bool) {
	m := cfg.Catalog.Models[name]
	if m == nil {
		return Issue{}, false // static validation reports unknown models
	}
	until, held := check(m.Upstream)
	if !held {
		return Issue{}, false
	}
	field := "model"
	hint := "override it with an available project model or choose a different preset or template"
	if fallback {
		field = "llm.fallbacks"
		hint = "replace the fallback with an available project model or choose a different preset or template"
	}
	return Issue{Severity: Error, Node: node, Field: field,
		Message: fmt.Sprintf("resolved model %q uses upstream %q, held until %s; %s", name, m.Upstream, until.UTC().Format(time.RFC3339), hint)}, true
}
