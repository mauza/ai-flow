package engine_test

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

func TestSelfHoningAuditContextTwoCandidates(t *testing.T) {
	const marker = "GOTCHA: SQLite single writer"
	const brief = "Story-map brief: reduce wasted audit input while preserving evidence for both candidates."
	const mapCommit = "abc1234"
	const projectMap = "### Storage\n\n" + marker
	candidates := []map[string]string{
		{"key": "compile-disk-pressure", "title": "Report disk pressure", "body": "Compiler exited with no space left on device after writing the race build cache."},
		{"key": "quota-reset-report", "title": "Report quota reset", "body": "Harness stopped at its quota limit without showing the reported reset time."},
	}

	h := newHarness(t)
	must(t, h.e.UpsertLedger(h.ctx, "sandbox", engine.LedgerEntry{
		Key: "bound-audit-rounds", Title: "Bound audit rounds", Status: engine.LedgerShipped,
	}))
	// Route through a switch so the proposal outputs are not also the previous step's outputs.
	id := h.flow(header + `  start: audit
  nodes:
    audit:
      type: agent
      model: ` + testModel + `
      prompt: Start from the Project map, Project improvement ledger, and any metrics or alerts in your context.
      outcomes: [proposed, done]
      outputs: { proposals: { type: array, items: { type: object } }, project_map: string, map_commit: string }
      max_visits: 2
      next: { proposed: revisit, done: $success }
    revisit:
      type: switch
      cases: [{ when: 'true', outcome: again }]
      default: stop
      next: { again: audit, stop: $fail }
`)
	must(t, h.st.CreateTask(h.ctx, &store.Task{
		ID: "audit-brief", Source: "test", Project: "sandbox", Title: "Audit context", Body: brief,
	}))
	must(t, h.st.UpdateRun(h.ctx, id, map[string]any{"task_id": "audit-brief"}))
	h.finish(id, "proposed", map[string]any{
		"proposals": candidates, "project_map": projectMap, "map_commit": mapCommit,
	})

	v, err := h.st.LastVisit(h.ctx, id)
	must(t, err)
	if v == nil || v.Node != "audit" || v.Visit != 2 {
		t.Fatalf("want audit visit 2, got %v (path: %s)", v, h.path(id))
	}
	r := h.run(id)
	res, err := h.e.Resolved(h.ctx, r)
	must(t, err)
	md := h.e.ContextMarkdown(h.ctx, r, res, res.Nodes["audit"], v.Seq)

	section := func(heading string, want ...string) string {
		t.Helper()
		_, rest, ok := strings.Cut(md, "## "+heading+"\n\n")
		if !ok {
			t.Fatalf("context missing section %q", heading)
		}
		body, _, _ := strings.Cut(rest, "\n## ")
		for _, text := range want {
			if !strings.Contains(body, text) {
				t.Fatalf("section %q missing %q:\n%s", heading, text, body)
			}
		}
		return body
	}
	section("Task", brief)
	section("Project map", projectMap, "git diff --stat "+mapCommit+"..HEAD")
	section("Project improvement ledger", "[shipped] `bound-audit-rounds`")
	history := section("Loop history", "audit#1", candidates[0]["key"], candidates[0]["body"], candidates[1]["key"], candidates[1]["body"])

	// One copy is required in the Project map of every request. Only count
	// copies beyond that one in this single ContextMarkdown result.
	redundant := strings.Count(md, marker) - 1
	t.Logf("SELF_HONING_CONTEXT bytes=%d redundant=%d", len(md), redundant)
	if redundant != 0 {
		t.Fatalf("want zero redundant copies of %q, got %d (%d in Loop history)", marker, redundant, strings.Count(history, marker))
	}
}
