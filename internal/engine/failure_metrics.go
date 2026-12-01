package engine

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

// Classify the visit that took the terminal edge, not every problem the flow
// encountered on the way. Error text is only used for known legacy diagnostics.
func failureCause(n *resolve.Node, v *store.Visit) string {
	var out struct {
		Limit    string
		ExitCode *int `json:"exit_code"`
	}
	_ = json.Unmarshal(v.Outputs, &out)
	if v.Type == flow.TypeAgent || v.Type == flow.TypeLLM {
		// Normal model results can declare an output called "limit"; only
		// a runner limit stop carries a limit kind as evidence of the cause.
		limitStop := (v.Status == store.VisitSucceeded && v.Outcome == flow.OutcomeLimit) ||
			(v.Status == store.VisitError && v.Outcome == "")
		if limitStop && slices.Contains(flow.LimitKinds, out.Limit) {
			return out.Limit
		}
		if v.Outcome == flow.OutcomeLimit ||
			strings.HasPrefix(v.Error, "flow token budget of ") || strings.HasPrefix(v.Error, "project cap of ") {
			return "limit"
		}
		if v.Status == store.VisitError && (strings.HasPrefix(v.Error, "agent finished without calling flow_finish") ||
			strings.HasPrefix(v.Error, "node timed out before calling flow_finish") ||
			strings.HasPrefix(v.Error, "pi exited without a result:") || strings.HasPrefix(v.Error, "opencode exited without a result:") ||
			strings.HasPrefix(v.Error, "codex exited without a result:")) {
			return "harness"
		}
	}
	if n == nil {
		return "other"
	}
	switch {
	case n.Type == flow.TypeCheck && v.Status == store.VisitSucceeded && (v.Outcome == "fail" || (out.ExitCode != nil && *out.ExitCode != 0)):
		return "validation"
	case n.Action == "wait_for_checks" && slices.Contains([]string{"failed", "none", "timeout"}, v.Outcome):
		return "ci"
	case (n.Preset == "code-review" || n.Preset == "deep-code-review") && slices.Contains([]string{"changes", "defects", "blocked"}, v.Outcome):
		return "review"
	case n.Action == "wait_for_deploy" && (v.Outcome == "timeout" || v.Outcome == "unreachable"),
		n.Action == "check_health" && (v.Outcome == "degraded" || v.Outcome == "timeout"),
		n.Action == "rollback_deploy" && (v.Outcome == "failed" || v.Outcome == "timeout"):
		return "deploy"
	}
	return "other"
}
