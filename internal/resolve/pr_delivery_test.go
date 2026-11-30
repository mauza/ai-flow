package resolve

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

func TestPlannedPRDelivery(t *testing.T) {
	cfg := loadCfg(t)
	project := cfg.Projects["sandbox"]
	project.Spec.Planner.RequirePRMerge = true
	project.Spec.Deploy = &config.Deploy{
		Branch: project.Spec.Base, Versions: []config.VersionProbe{{URL: "https://example.com/version"}},
		Rollback: &config.RollbackSpec{Workflow: "rollback.yml"},
	}
	const prefix = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: publish-game-through-ai-flow, project: sandbox}
spec:
  start: pr
  nodes:
    pr: {type: action, action: open_pull_request, next: {done: ci}}
    ci: {type: action, action: wait_for_checks, next: {passed: $success, failed: $fail, none: $fail, timeout: $fail}}
`
	const release = `    merge: {type: action, action: merge_pull_request, next: {merged: live, conflict: $fail, blocked: $fail, timeout: $fail}}
    live: {type: action, action: wait_for_deploy, next: {deployed: soak, timeout: $fail}}
    soak: {type: action, action: check_health, next: {healthy: $success, degraded: $fail, timeout: $fail}}
`
	deliver := strings.Replace(prefix, "passed: $success", "passed: merge", 1) + release
	rollback := strings.Replace(deliver, "degraded: $fail", "degraded: rollback", 1) + `    rollback: {type: action, action: rollback_deploy, next: {rolled_back: revert_pr, failed: $fail, timeout: $fail}}
    revert_pr: {type: action, action: open_pull_request, next: {done: revert_ci}}
    revert_ci: {type: action, action: wait_for_checks, next: {passed: revert_merge, failed: $fail, none: $fail, timeout: $fail}}
    revert_merge: {type: action, action: merge_pull_request, next: {merged: $fail, conflict: $fail, blocked: $fail, timeout: $fail}}
`
	for _, tc := range []struct{ name, src, want string }{
		{"approved docs PR parks at green CI", prefix, "successful merge"},
		{"docs PR taking normal release path", deliver, ""},
		{"merge without deployment verification", strings.Replace(deliver, "merged: live", "merged: $success", 1), "without check_health"},
		{"rollback and source revert retain failure handling", rollback, ""},
		{"new revert PR cannot park after earlier merge", strings.Replace(rollback, "passed: revert_merge", "passed: $success", 1), "successful merge"},
		{"blocked merge tries to succeed", strings.Replace(deliver, "blocked: $fail", "blocked: $success", 1), "successful merge"},
		{"draft creation", strings.Replace(deliver, "action: open_pull_request,", "action: open_pull_request, with: {draft: true},", 1), "draft"},
		{"templated draft", strings.Replace(deliver, "action: open_pull_request,", "action: open_pull_request, with: {draft: '${{ task.title }}'},", 1), "draft"},
		{"explicit non-draft", strings.Replace(deliver, "action: open_pull_request,", "action: open_pull_request, with: {draft: false},", 1), ""},
		{"read-only report", strings.Replace(prefix, "action: open_pull_request", "action: comment_task", 1), ""},
		{"explicit failure", strings.Replace(prefix, "passed: $success", "passed: $fail", 1), ""},
		{"exhausted open does not open a PR", strings.Replace(deliver, "action: open_pull_request,", "action: open_pull_request, max_visits: 1, on_exhausted: $success,", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := flow.Parse([]byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			var problems []string
			for _, i := range ValidatePlanned(Resolve(f, cfg), cfg) {
				if i.Severity == Error {
					problems = append(problems, i.String())
				}
			}
			if tc.want == "" && len(problems) != 0 || tc.want != "" && !strings.Contains(strings.Join(problems, "\n"), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, problems)
			}
		})
	}
	f, err := flow.Parse([]byte(prefix))
	if err != nil {
		t.Fatal(err)
	}
	if issues := Validate(Resolve(f, cfg), cfg); HasErrors(issues) {
		t.Fatalf("existing flow must keep validating after opt-in: %v", issues)
	}
	project.Spec.Planner.RequirePRMerge = false
	if issues := ValidatePlanned(Resolve(f, cfg), cfg); HasErrors(issues) {
		t.Fatalf("default behavior changed: %v", issues)
	}
}
