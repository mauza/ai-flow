package app

import (
	"encoding/json"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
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
