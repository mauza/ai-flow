package engine

import (
	"encoding/json"
	"strings"

	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

// PreparedRevert recognizes the built-in revert procedure, not arbitrary second
// merges. Its input names the original merge and its result records a commit.
func PreparedRevert(res *resolve.Resolved, v *store.Visit, original string) bool {
	n := res.Nodes[v.Node]
	return original != "" && v.Status == store.VisitSucceeded && v.CommitSHA != "" && n != nil &&
		((n.Preset == "revert-deploy" && n.Inputs["sha"] == "${{ run.merged_sha }}" && v.Outcome == "pass") ||
			(n.Preset == "resolve-revert" && strings.Contains(n.Prompt, "${{ run.merged_sha }}") && v.Outcome == "reverted"))
}

// revertOriginal links the merged PR's actual head to the revert preparation.
func revertOriginal(res *resolve.Resolved, vs []*store.Visit, head string) string {
	var original, prepared string
	for _, v := range vs {
		if v.Status != store.VisitSucceeded {
			continue
		}
		if n := res.Nodes[v.Node]; n != nil && n.Action == "merge_pull_request" && v.Outcome == "merged" {
			var out struct{ SHA string }
			_ = json.Unmarshal(v.Outputs, &out)
			original, prepared = out.SHA, ""
		} else if PreparedRevert(res, v, original) {
			prepared = v.CommitSHA
		}
	}
	if prepared != "" && strings.EqualFold(head, prepared) {
		return original
	}
	return ""
}
