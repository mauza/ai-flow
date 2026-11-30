package app

import (
	"testing"

	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/storymap"
)

func failedWork(card, runErr string) *MapWork {
	return &MapWork{
		Scope: storymap.Scope{Kind: "task", ID: card, Tasks: []string{card}},
		Task:  &store.Task{Status: store.TaskFailed, UpdatedAt: 1},
		Run:   &store.Run{Status: store.RunFailed, Error: runErr},
	}
}

// A run that failed only because the upstream subscription quota ran out says
// nothing about the card: it must not use up the card's attempts.
func TestCardHistoryQuotaFailuresDoNotBurnAttempts(t *testing.T) {
	quota := "implement#1: trace_verification: agent finished without calling flow_finish: agy: exit status 3: error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 95h41m42s."
	limitKind := "implement#1: quota_exhausted: agy: exit status 3"
	real := "implement#1: tests failed after 3 tries"

	cases := []struct {
		name    string
		works   []*MapWork // newest first
		handled bool
	}{
		{"three quota failures", []*MapWork{failedWork("c", quota), failedWork("c", limitKind), failedWork("c", quota)}, false},
		{"three real failures", []*MapWork{failedWork("c", real), failedWork("c", real), failedWork("c", real)}, true},
		{"quota failures do not hide real ones", []*MapWork{failedWork("c", quota), failedWork("c", real), failedWork("c", quota), failedWork("c", real), failedWork("c", real)}, true},
	}
	for _, c := range cases {
		handled, _, failed := cardHistory(c.works, 3, 1_000)
		if handled["c"] != c.handled {
			t.Errorf("%s: handled = %v, want %v", c.name, handled["c"], c.handled)
		}
		if failed["c"] == nil {
			t.Errorf("%s: the newest failure must stay available for the retry note", c.name)
		}
	}
}
