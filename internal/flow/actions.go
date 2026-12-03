package flow

import (
	"sort"
	"time"
)

// ActionSpec describes a built-in action: what it can emit, what it accepts,
// and whether it waits. A waiting action is polled by the engine across ticks
// until it finishes or its timeout passes, which adds a `timeout` outcome.
type ActionSpec struct {
	Outcomes []string
	Optional []string // outcomes a node may declare and route, emitted only when it does; others need not route them
	With     []string // accepted `with` keys
	Outputs  map[string]any
	Waits    bool
	Timeout  time.Duration // default when the node sets none (waiting actions)
	Doc      string        // one line for the planner menu
}

// MaxCheckWait caps the elapsed time of a wait_for_checks visit, even when
// its configured or previously resolved timeout is longer.
const MaxCheckWait = 10 * time.Minute

// Actions is every built-in action.
var Actions = map[string]ActionSpec{
	"open_pull_request": {
		Outcomes: []string{"done"}, With: []string{"title", "body", "draft"},
		Outputs: map[string]any{"url": "string", "number": "integer"},
		Doc:     "opens (or updates) a PR from the run branch. Outcome: done.",
	},
	"comment_task": {
		Outcomes: []string{"done"}, With: []string{"body"},
		Doc: "comments on the source task. Outcome: done.",
	},
	"merge_pull_request": {
		Outcomes: []string{"merged", "conflict", "blocked"}, With: []string{"method"},
		Outputs: map[string]any{"sha": "string", "previous_sha": "string", "number": "integer", "url": "string"},
		// Long enough to wait out another run's release (rollout + soak).
		Waits: true, Timeout: 90 * time.Minute,
		Doc: "merges the run's PR (method: merge by default, so it can be reverted). In a project whose deploy branch is the PR base, merging IS the production deploy, and it waits while another run of the project is still verifying its own release. Outcomes: merged (outputs.sha), conflict, blocked, timeout.",
	},
	"wait_for_checks": {
		Outcomes: []string{"passed", "failed", "none"}, With: []string{"ref", "checks", "settle"},
		Outputs: map[string]any{"ref": "string", "failed": []any{"string"}, "checks": []any{"string"}, "log_tail": "string", "reason": "string"},
		// Keep the resolved default; the engine also caps the elapsed wait.
		Waits: true, Timeout: 45 * time.Minute,
		Doc: "waits for GitHub CI (check runs and statuses) on ref (default: the run branch head; use a merge sha for post-merge build/deploy workflows); checks: names to require. Polls at least 15s apart by default, for at most 10m per visit (a shorter node timeout still applies). Outcomes: passed, failed (outputs.failed; also when the run's PR conflicts with its base, since GitHub then runs no PR CI), none (outputs.reason: observed CI-skip directive or no CI reported within settle, default 2m), timeout.",
	},
	"wait_for_deploy": {
		Outcomes: []string{"deployed"}, Optional: []string{OutcomeUnreachable}, With: []string{"expect"},
		Outputs: map[string]any{"version": "string", "failed": []any{"string"}, "log_tail": "string"},
		Waits:   true, Timeout: 20 * time.Minute,
		Doc: "waits until every version endpoint of the project's deploy target reports the expected commit (previous_release verifies each endpoint against its own pre-merge observation; default: the run's latest merge). Outcomes: deployed, timeout (the endpoints answered but never with that commit, or answered unhealthy; also at once when CI on that commit fails: outputs.failed, outputs.log_tail), and optionally unreachable (no endpoint gave any HTTP answer for the whole wait, outputs.log_tail has the last errors): the probes cannot tell an outside outage from a release that stops every instance starting, so never roll back or revert on it alone; keep probing, then report what was observed and that release health is unconfirmed.",
	},
	"run_workflow": {
		Outcomes: []string{"succeeded", "failed"}, With: []string{"workflow", "note"},
		Outputs: map[string]any{"url": "string"},
		Waits:   true, Timeout: 2 * time.Hour,
		Doc: "runs one of the project's listed GitHub Actions workflows (with.workflow is its name) on the base branch and waits for it; with.note is text for the workflow, such as a changelog. It runs merged code only, so put it after the change is live and healthy. Outcomes: succeeded, failed (outputs.url), timeout.",
	},
	"rollback_deploy": {
		Outcomes: []string{"rolled_back", "failed"}, With: []string{"sha"},
		Outputs: map[string]any{"url": "string", "previous": "string"},
		Waits:   true, Timeout: 10 * time.Minute,
		Doc: "fast rollback without a rebuild: dispatches the project's deploy.rollback workflow for the release (default: the run's latest merge) and waits for it. Follow with wait_for_deploy expecting previous_release. Outcomes: rolled_back, failed, timeout.",
	},
	"check_health": {
		Outcomes: []string{"healthy", "degraded"}, With: []string{"duration", "sustain"},
		Outputs: map[string]any{"violations": []any{"string"}, "polls": "integer"},
		Waits:   true, Timeout: 30 * time.Minute,
		Doc: "soaks the deployed app for duration (default 10m): the project's health PromQL queries and URL probe, polled; a check failing on consecutive polls for at least sustain (default 90s, so a rollout blip is not a regression) is degraded. Outcomes: healthy, degraded (outputs.violations), timeout.",
	},
	"query_metrics": {
		Outcomes: []string{"ok", "alert", "unavailable"}, With: []string{"queries"},
		Outputs: map[string]any{"alerts": []any{"string"}, "summary": "string"},
		Doc:     "queries Prometheus/VictoriaMetrics once using the project's observability/deploy health queries (or with.queries, a list of {name,query,max} objects or bare PromQL strings, max 0). Outcomes: ok, alert (outputs.alerts), unavailable.",
	},
	"create_tasks": {
		Outcomes: []string{"created", "none"}, With: []string{"items", "max", "plan", "source"},
		Outputs: map[string]any{"created": "integer", "skipped": "integer", "task_ids": []any{"string"}},
		Doc:     "spawns bounded, deduplicated child tasks from with.items (JSON array of strings or {key,title,body,category} objects), skipping duplicates and items already shipped/rejected in the project ledger. Outcomes: created, none.",
	},
}

// ActionNames lists the built-in actions in a stable order.
func ActionNames() []string {
	names := make([]string, 0, len(Actions))
	for n := range Actions {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
