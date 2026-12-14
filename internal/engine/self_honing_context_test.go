package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

func TestSelfHoningAuditContextSizeRegression(t *testing.T) {
	const (
		brief      = "Self-honing audit: verify fleet failures before proposing changes."
		mission    = "Ship verified improvements without weakening release checks."
		projectMap = "### Storage\n\nPreserve SQLite exclusive locking."
		mapCommit  = "abc1234"
	)
	// Use the fixture's existing byte pins as fixed ceilings: smaller contexts
	// are fine as long as they retain the required evidence. Replacing the
	// Previous step history reference with its original outputs JSON (proposal,
	// project_map, and map_commit) grew the assembled contexts as follows:
	//   compile-disk-pressure: 3734 baseline/ceiling -> 4017 bytes (+283)
	//   quota-reset-report:     3719 baseline/ceiling -> 4005 bytes (+286)
	candidates := [2]struct {
		key, title, evidence, summary string
		maxContextBytes               int
	}{
		{
			key:             "compile-disk-pressure",
			title:           "Report disk pressure",
			evidence:        "Race compilation ran out of space after writing 4 GiB to its build cache.",
			summary:         "Compilation failed during the race build.",
			maxContextBytes: 3734,
		},
		{
			key:             "quota-reset-report",
			title:           "Report quota reset",
			evidence:        "The direct harness reported a reset in 40m19s before stopping at its quota limit.",
			summary:         "The direct harness exhausted quota.",
			maxContextBytes: 3719,
		},
	}

	for i, candidate := range candidates {
		t.Run(candidate.key, func(t *testing.T) {
			h := newHarness(t)
			h.e.SetNorthStar(func(context.Context, string) string { return "### Mission\n\n" + mission })
			must(t, h.e.UpsertLedger(h.ctx, "sandbox", engine.LedgerEntry{
				Key: "bound-audit-rounds", Title: "Bound audit rounds", Status: engine.LedgerShipped,
			}))
			// Revisit once so each candidate request includes evidence from its first pass.
			id := h.flow(header + `  start: audit
  nodes:
    audit:
      type: agent
      model: ` + testModel + `
      runtime: agent-go
      prompt: Verify the candidate against the evidence.
      outcomes: [proposed, done]
      outputs: { proposals: { type: array, items: { type: object } }, project_map: string, map_commit: string }
      max_visits: 2
      next: { proposed: audit, done: $success }
`)
			must(t, h.st.CreateTask(h.ctx, &store.Task{
				ID: "audit-size-brief", Source: "test", Project: "sandbox", Title: "Self-honing audit", Body: brief,
			}))
			must(t, h.st.UpdateRun(h.ctx, id, map[string]any{"task_id": "audit-size-brief"}))
			first, err := h.st.LastVisit(h.ctx, id)
			must(t, err)
			if first == nil || first.Node != "audit" || first.Visit != 1 {
				t.Fatalf("want audit visit 1, got %v", first)
			}
			must(t, h.st.UpdateVisit(h.ctx, id, first.Seq, map[string]any{"summary": candidate.summary}))
			proposals := []map[string]string{{"key": candidate.key, "title": candidate.title, "body": candidate.evidence}}
			h.finish(id, "proposed", map[string]any{
				"proposals":   proposals,
				"project_map": projectMap, "map_commit": mapCommit,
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

			required := []struct{ heading, text string }{
				{"Task", brief},
				{"Product north star", "### Mission\n\n" + mission},
				{"Project map", projectMap},
				{"Project map", "git diff --stat " + mapCommit + "..HEAD"},
				{"Project improvement ledger", "[shipped] `bound-audit-rounds`: Bound audit rounds"},
			}
			section := func(md, heading string) string {
				_, rest, _ := strings.Cut(md, "## "+heading+"\n\n")
				body, _, _ := strings.Cut(rest, "\n## ")
				return body
			}
			checkEvidence := func(md string) error {
				for _, want := range required {
					if !strings.Contains(section(md, want.heading), want.text) {
						return fmt.Errorf("section %q missing %q", want.heading, want.text)
					}
				}
				history := section(md, "Loop history")
				_, pass, _ := strings.Cut(history, "\n- audit#1 ")
				_, outputs, _ := strings.Cut(pass, "\n")
				line, _, _ := strings.Cut(outputs, "\n")
				payload, ok := strings.CutPrefix(line, "  outputs: ")
				if !ok {
					return fmt.Errorf("Loop history missing audit#1 outputs")
				}
				var got struct {
					Proposals []map[string]string `json:"proposals"`
				}
				if err := json.Unmarshal([]byte(payload), &got); err != nil {
					return fmt.Errorf("decode audit#1 outputs in Loop history: %w", err)
				}
				if !reflect.DeepEqual(got.Proposals, proposals) {
					return fmt.Errorf("audit#1 proposals = %v, want %v", got.Proposals, proposals)
				}
				return nil
			}
			must(t, checkEvidence(md))

			// Check evidence independently of the size ceiling. Swapping proposal fields
			// preserves both the byte count and every candidate string.
			reject := func(mutated, wantError string) {
				t.Helper()
				if err := checkEvidence(mutated); err == nil || !strings.HasPrefix(err.Error(), wantError) {
					t.Errorf("checkEvidence returned %v, want error starting with %q", err, wantError)
				}
			}
			for _, want := range required {
				reject(strings.ReplaceAll(md, want.text, ""), fmt.Sprintf("section %q missing %q", want.heading, want.text))
			}
			reject(strings.ReplaceAll(md, candidate.evidence, ""), "audit#1 proposals =")
			reject(strings.ReplaceAll(md, candidate.evidence, candidates[1-i].evidence), "audit#1 proposals =")
			swap := strings.NewReplacer(candidate.title, candidate.evidence, candidate.evidence, candidate.title)
			reject(swap.Replace(md), "audit#1 proposals =")

			gotBytes := len(md)
			t.Logf("assembled candidate context: %d bytes (ceiling %d)", gotBytes, candidate.maxContextBytes)
			if gotBytes > candidate.maxContextBytes {
				t.Errorf("assembled candidate context size = %d bytes, exceeds ceiling of %d bytes", gotBytes, candidate.maxContextBytes)
			}
		})
	}
}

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

func TestSelfHoningCandidateContextBound(t *testing.T) {
	const (
		brief      = "Story-map brief: investigate two fleet failures."
		goal       = "Verify causes before proposing changes."
		principle  = "Do not weaken release checks."
		mapMarker  = "Preserve SQLite exclusive locking."
		projectMap = "### Storage\n\n" + mapMarker
		mapCommit  = "abc1234"
		summary    = "Two candidates need evidence."
		logTail    = "Audit collected two failure summaries."
	)
	candidates := []map[string]string{
		{"key": "compile-disk-pressure", "title": "Report disk pressure", "body": "Race compilation ran out of space; verify the affected volume before changing storage."},
		{"key": "quota-reset-report", "title": "Report quota reset", "body": "Direct harness reported a 40-minute reset; check pinned fallback policy before proposing a fix."},
	}

	h := newHarness(t)
	h.e.SetNorthStar(func(context.Context, string) string { return "### Principles\n\n" + principle })
	must(t, h.e.UpsertLedger(h.ctx, "sandbox", engine.LedgerEntry{
		Key: "bound-audit-rounds", Title: "Bound audit rounds", Status: engine.LedgerShipped,
	}))
	// A direct self-loop makes audit#1 both a history pass and the previous step.
	id := h.flow(header + `  description: ` + goal + `
  start: audit
  nodes:
    audit:
      type: agent
      model: ` + testModel + `
      runtime: agent-go
      prompt: Assess the fleet failures.
      outcomes: [proposed, done]
      outputs: { proposals: { type: array, items: { type: object } }, project_map: string, map_commit: string, log_tail: string }
      max_visits: 2
      next: { proposed: audit, done: $success }
`)
	must(t, h.st.CreateTask(h.ctx, &store.Task{
		ID: "candidate-brief", Source: "test", Project: "sandbox", Title: "Audit candidates", Body: brief,
	}))
	must(t, h.st.UpdateRun(h.ctx, id, map[string]any{"task_id": "candidate-brief"}))
	first, err := h.st.LastVisit(h.ctx, id)
	must(t, err)
	if first == nil || first.Node != "audit" || first.Visit != 1 {
		t.Fatalf("want audit visit 1, got %v (path: %s)", first, h.path(id))
	}
	must(t, h.st.UpdateVisit(h.ctx, id, first.Seq, map[string]any{"summary": summary}))
	h.finish(id, "proposed", map[string]any{
		"proposals": candidates, "project_map": projectMap, "map_commit": mapCommit, "log_tail": logTail,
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

	section := func(t *testing.T, heading string, want ...string) string {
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
	section(t, "Task", brief, "Flow goal: "+goal)
	section(t, "Product north star", principle)
	section(t, "Project map", projectMap, "git diff --stat "+mapCommit+"..HEAD")
	section(t, "Project improvement ledger", "[shipped] `bound-audit-rounds`")
	section(t, "Converging", "block only on", "Evidence for blocking findings")
	section(t, "Runtime", "`agent-go`", "Go toolchain")
	section(t, "Branch", "Working on `"+r.Branch+"`", "Do not fetch, pull or push")
	section(t, "Flow so far", "audit#1 → proposed: "+summary)
	wantHistory := []string{"audit#1"}
	for _, candidate := range candidates {
		wantHistory = append(wantHistory, candidate["key"], candidate["title"], candidate["body"])
	}
	section(t, "Loop history", wantHistory...)
	previous := section(t, "Previous step: audit → proposed", summary, "Output (tail):", logTail)
	_, output, _ := strings.Cut(previous, "\nOutputs:\n\n```json\n")
	payload, _, _ := strings.Cut(output, "\n```")
	if copies := strings.Count(md, mapMarker) - strings.Count(payload, mapMarker); copies != 1 {
		t.Fatalf("want one project map copy outside previous-step Outputs JSON, got %d", copies)
	}

	// The proposals are complete in Loop history, so the previous step needs
	// no second JSON copy. Its summary and log tail are not part of this bound.
	const maxPreviousOutputBytes = 0
	t.Logf("assembled context: %d bytes; previous-step Outputs JSON: %d bytes (bound %d)", len(md), len(payload), maxPreviousOutputBytes)
	if len(payload) > maxPreviousOutputBytes {
		t.Fatalf("redundant previous-step Outputs JSON exceeds bound: got %d bytes, want at most %d", len(payload), maxPreviousOutputBytes)
	}

	section(t, "Previous step: audit → proposed", "Outputs: see `audit#1` in Loop history.")

	t.Run("clipped history keeps previous outputs", func(t *testing.T) {
		// Put the second candidate beyond the Loop history budget.
		firstBody := candidates[0]["body"]
		candidates[0]["body"] = firstBody + strings.Repeat(" More disk evidence.", 500)
		outputs, err := json.Marshal(map[string]any{
			"proposals": candidates, "project_map": projectMap, "map_commit": mapCommit, "log_tail": logTail,
		})
		must(t, err)
		must(t, h.st.UpdateVisit(h.ctx, id, first.Seq, map[string]any{"outputs": outputs}))
		md = h.e.ContextMarkdown(h.ctx, r, res, res.Nodes["audit"], v.Seq)
		history := section(t, "Loop history", firstBody)
		if !strings.HasSuffix(strings.TrimSpace(history), "…") || strings.Contains(history, candidates[1]["key"]) {
			t.Fatal("expected Loop history to clip the pass before the second candidate")
		}
		previous := section(t, "Previous step: audit → proposed", summary, "Output (tail):", logTail)
		_, output, _ := strings.Cut(previous, "\nOutputs:\n\n```json\n")
		payload, _, _ := strings.Cut(output, "\n```")
		var got struct {
			Proposals []map[string]string `json:"proposals"`
		}
		must(t, json.Unmarshal([]byte(payload), &got))
		if !reflect.DeepEqual(got.Proposals, candidates) {
			t.Fatal("expected both complete candidates in Previous step")
		}
	})
}
