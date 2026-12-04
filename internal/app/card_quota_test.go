package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/storymap"
)

func failedWork(card, runErr string, quota bool) *MapWork {
	return &MapWork{
		Scope:        storymap.Scope{Kind: "task", ID: card, Tasks: []string{card}},
		Task:         &store.Task{Status: store.TaskFailed, UpdatedAt: 1},
		Run:          &store.Run{Status: store.RunFailed, Error: runErr},
		QuotaLimited: quota,
	}
}

// A run that failed only because the upstream subscription quota ran out says
// nothing about the card: it must not use up the card's attempts.
func TestCardHistoryQuotaFailuresDoNotBurnAttempts(t *testing.T) {
	cases := []struct {
		name    string
		works   []*MapWork // newest first
		handled bool
	}{
		{"three quota failures", []*MapWork{failedWork("c", "x", true), failedWork("c", "x", true), failedWork("c", "x", true)}, false},
		{"three real failures", []*MapWork{failedWork("c", "x", false), failedWork("c", "x", false), failedWork("c", "x", false)}, true},
		{"quota failures do not hide real ones", []*MapWork{failedWork("c", "x", true), failedWork("c", "x", false), failedWork("c", "x", true), failedWork("c", "x", false), failedWork("c", "x", false)}, true},
		// Text alone no longer decides: a run error that merely says "quota".
		{"quota words in a real failure", []*MapWork{
			failedWork("c", "database quota exceeded", false), failedWork("c", "Individual quota reached", false), failedWork("c", "quota_exhausted: x", false)}, true},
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

func TestIsInvalidModelRunError(t *testing.T) {
	if !isInvalidModelRunError(`describe_change: rate_limited: antigravity ERROR: invalid model selection (--model "gemini-3.8-flash-low"): model gemini-3.8-flash-low is not recognized as a known model`) {
		t.Fatal("want true for invalid model selection error")
	}
	if isInvalidModelRunError("verify: test failed with exit status 1") {
		t.Fatal("want false for ordinary test failure")
	}
}

func TestCardHistoryDistinguishesPullRequestDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, status       string
		handled, completed bool
	}{
		{"closed without merging", engine.LedgerRejected, false, false},
		{"rolled back after merge", engine.LedgerReverted, false, false},
		{"open", engine.LedgerPROpen, true, false},
		{"unknown", "", true, false},
		{"merged by a human", engine.LedgerShipped, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &MapWork{
				Scope:             storymap.Scope{Tasks: []string{"c"}},
				Task:              &store.Task{Status: store.TaskSucceeded, UpdatedAt: 1},
				Run:               &store.Run{Status: store.RunSucceeded, PRURL: "https://github.com/o/r/pull/7"},
				PullRequestStatus: tc.status,
			}
			handled, completed, failed := cardHistory([]*MapWork{w}, 3, 1_000)
			if handled["c"] != tc.handled || completed["c"] != tc.completed {
				t.Fatalf("handled=%v, completed=%v; want %v, %v", handled["c"], completed["c"], tc.handled, tc.completed)
			}
			if !tc.handled && failed["c"] != w {
				t.Fatal("expected retry context for the unmerged PR")
			}
		})
	}
}

func TestScheduleRechecksClosedAndOlderPullRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/1":
			// A prior closed ledger entry may have been replaced on retry.
			_, _ = w.Write([]byte(`{"state":"closed","merged":false}`))
		case "/repos/o/r/pulls/2":
			_, _ = w.Write([]byte(`{"state":"open","merged":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := &App{GitHub: github.New(srv.URL, "test-token")}
	work := func(card, url, state string) *MapWork {
		return &MapWork{
			Scope:             storymap.Scope{Tasks: []string{card}},
			Task:              &store.Task{Status: store.TaskSucceeded, UpdatedAt: 1},
			Run:               &store.Run{Status: store.RunSucceeded, PRURL: url},
			PullRequestStatus: state,
		}
	}
	olderClosed := work("old", "https://github.com/o/r/pull/1", "")
	reopened := work("reopened", "https://github.com/o/r/pull/2", engine.LedgerRejected)
	works := []*MapWork{olderClosed, reopened}
	a.refreshStoryMapPulls(t.Context(), works, map[string]bool{"old": true, "reopened": true})
	handled, completed, failed := cardHistory(works, 3, 1_000)
	if handled["old"] || completed["old"] || failed["old"] != olderClosed {
		t.Fatalf("closed PR should be retriable: %v %v %v", handled, completed, failed)
	}
	if !handled["reopened"] || completed["reopened"] || failed["reopened"] != nil {
		t.Fatalf("reopened PR should block duplicates: %v %v %v", handled, completed, failed)
	}
}

func TestStoryMapPRUsesRecordedMerge(t *testing.T) {
	a, _ := reportApp(t, "{}")
	for _, tc := range []struct {
		name, want string
		steps      []string
	}{
		{"opened", engine.LedgerPROpen, []string{"ship:blocked"}},
		{"merged", engine.LedgerShipped, []string{"ship:merged"}},
		{"rolled-back", engine.LedgerReverted, []string{"ship:merged", "back:rolled_back"}},
	} {
		run := releaseRun(t, a, tc.name, store.RunSucceeded, tc.steps...)
		if got := a.mapPullRequestStatus(t.Context(), run, engine.LedgerPROpen); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
