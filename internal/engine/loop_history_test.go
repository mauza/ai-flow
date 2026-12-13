package engine

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mauza/ai-flow/internal/store"
)

func TestLoopHistoryPreservesRevisitedList(t *testing.T) {
	findings := make([]string, 20)
	for i := range findings {
		findings[i] = fmt.Sprintf("Finding %02d: keep this unresolved item on the work queue for a later pass", i+1)
	}
	queue, err := json.Marshal(map[string][]string{"open": findings})
	if err != nil {
		t.Fatal(err)
	}
	review := `{"notes":"` + strings.Repeat("x", 725) + `"}`
	const reviewPasses = 10
	// Even after dropping the oldest review, the full queue and the remaining
	// reviews cannot fit together, so some newer competing history must go too.
	if len(queue) <= 800 || len(queue) >= loopHistoryBudget || len(queue)+(reviewPasses-1)*len(review) <= loopHistoryBudget {
		t.Fatalf("fixture must need trimming only with competing history: queue=%d bytes, nine reviews=%d bytes, budget=%d", len(queue), (reviewPasses-1)*len(review), loopHistoryBudget)
	}

	var done []*store.Visit
	for pass := 1; pass <= reviewPasses; pass++ {
		done = append(done, &store.Visit{Node: "review", Visit: pass, Outcome: "again", Outputs: json.RawMessage(review)})
		if pass == 1 {
			done = append(done, &store.Visit{Node: "fix", Visit: 1, Outcome: "done", Outputs: queue})
		}
	}
	var sb strings.Builder
	writeLoopHistory(&sb, done, "fix", nil)
	history := sb.String()

	_, fix, ok := strings.Cut(history, "- fix#1 \u2192 done: \n  outputs: ")
	if !ok {
		t.Fatal("loop history for revisited fix is missing fix#1 outputs")
	}
	rendered, _, _ := strings.Cut(fix, "\n")
	if rendered != string(queue) {
		t.Errorf("fix#1 must render all 20 open findings in order: got %d bytes, ending in %q; want %d bytes", len(rendered), rendered[max(0, len(rendered)-60):], len(queue))
	}
	if strings.Contains(history, "- review#1 ") || !strings.Contains(history, "- review#10 ") {
		t.Error("expected older competing review history to be trimmed before fix#1, while retaining the latest review")
	}
	if len(history) > loopHistoryBudget {
		t.Errorf("rendered loop history is %d bytes; budget is %d", len(history), loopHistoryBudget)
	}
}

func TestLoopHistoryProtectedListsOverflow(t *testing.T) {
	queue := json.RawMessage(`{"open":["` + strings.Repeat("x", 3000) + `"]}`)
	done := []*store.Visit{
		{Node: "fix", Visit: 1, Outputs: queue},
		{Node: "review", Visit: 1},
		{Node: "fix", Visit: 2, Outputs: queue},
		{Node: "fix", Visit: 3, Outputs: queue},
		{Node: "review", Visit: 2},
	}
	var sb strings.Builder
	writeLoopHistory(&sb, done, "fix", nil)
	history := sb.String()
	if len(history) > loopHistoryBudget {
		t.Errorf("rendered loop history is %d bytes; budget is %d", len(history), loopHistoryBudget)
	}
	if strings.Contains(history, "- review#") || strings.Contains(history, "- fix#1 ") {
		t.Error("expected competing reviews and the oldest protected pass to be dropped")
	}
	second := strings.Index(history, "- fix#2 ")
	third := strings.Index(history, "- fix#3 ")
	if second == -1 || third <= second || strings.Count(history, "\n  outputs: "+string(queue)+"\n") != 2 {
		t.Error("expected the two newest queues to render whole in visit order")
	}
}

func TestLoopHistorySingleOversizedList(t *testing.T) {
	queue := json.RawMessage(`{"open":["` + strings.Repeat("\u754c", loopHistoryBudget) + `"]}`)
	var sb strings.Builder
	writeLoopHistory(&sb, []*store.Visit{{Node: "fix", Visit: 1, Outputs: queue}}, "fix", nil)
	history := sb.String()
	if len(history) > loopHistoryBudget {
		t.Errorf("rendered loop history is %d bytes; budget is %d", len(history), loopHistoryBudget)
	}
	if !strings.Contains(history, "- fix#1 ") || !strings.Contains(history, `outputs: {"open":["`) || !strings.HasSuffix(history, "\u2026\n\n") {
		t.Error("expected the sole protected pass to retain its heading and visibly clipped outputs")
	}
	if !utf8.ValidString(history) {
		t.Error("clipping must not split a UTF-8 character")
	}
}
