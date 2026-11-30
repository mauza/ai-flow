package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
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

func visitFailing(model, errText string, outputs map[string]any) *store.Visit {
	raw, _ := json.Marshal(outputs)
	return &store.Visit{Seq: 3, Status: store.VisitError, Model: model, Error: errText, Outputs: raw}
}

func TestQuotaLimitedFromTheFailingVisit(t *testing.T) {
	cfg := &config.Config{
		Env: config.Environment{LLM: config.LLM{Upstreams: map[string]config.Upstream{
			"antigravity": {Type: config.UpstreamAntigravity},
			"home":        {BaseURL: "http://litellm/v1"},
		}}},
		Catalog: config.Catalog{Models: map[string]*config.Model{
			"gemini": {Upstream: "antigravity"}, "gpt": {Upstream: "home"},
		}},
	}
	agy := "agent finished without calling flow_finish: agy: exit status 3: error: Individual quota reached. Resets in 95h41m42s.\nAGY_ERROR: {\"status\":\"RESOURCE_EXHAUSTED\",\"error_code\":429}"
	cases := []struct {
		name string
		vs   []*store.Visit
		want bool
	}{
		{"typed limit from the runner", []*store.Visit{visitFailing("gpt", "quota_exhausted: upstream said so", map[string]any{"limit": flow.LimitQuotaExhausted})}, true},
		{"typed rate limit is not a quota", []*store.Visit{visitFailing("gpt", "rate_limited: x", map[string]any{"limit": flow.LimitRateLimited})}, false},
		{"database quota on a non-agy step", []*store.Visit{visitFailing("gpt", "psql: database quota exceeded", nil)}, false},
		{"agy text on an older antigravity visit", []*store.Visit{visitFailing("gemini", agy, nil)}, true},
		{"agy text on a visit that did not run agy", []*store.Visit{visitFailing("gpt", agy, nil)}, false},
		{"bare quota text on an antigravity visit", []*store.Visit{visitFailing("gemini", "disk quota exceeded in the repo", nil)}, false},
		{"the last error decides", []*store.Visit{
			visitFailing("gpt", "x", map[string]any{"limit": flow.LimitQuotaExhausted}),
			{Seq: 4, Status: store.VisitError, Model: "gpt", Error: "tests failed"},
		}, false},
		{"no error visit", []*store.Visit{{Seq: 1, Status: store.VisitSucceeded}}, false},
	}
	for _, c := range cases {
		if got := quotaLimited(cfg, c.vs); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCardHistoryDistinguishesPullRequestDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, status       string
		handled, completed bool
	}{
		{"closed without merging", engine.LedgerRejected, false, false},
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
