package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/store"
	"sigs.k8s.io/yaml"
)

func TestAgedDraftsInAttentionAndChangelog(t *testing.T) {
	now := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, review string
		want         int
	}{
		{"default", "", 1},
		{"override with drafts forbidden", "drafts: false\ndraft_attention_after: 48h", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := reportApp(t, "unused")
			a.LLM = nil
			cfg := a.Cfg.Current()
			p := cfg.Projects["sandbox"]
			p.Spec.Changelog = &config.ProjectChangelog{}
			if tc.review != "" {
				p.Spec.Review = &config.Review{}
				if err := yaml.Unmarshal([]byte(tc.review), p.Spec.Review); err != nil {
					t.Fatal(err)
				}
			} else {
				p.Spec.Review = nil
			}
			cfg.Catalog.Grants[p.Spec.Repo].URL = "https://github.com/o/sandbox.git"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/o/sandbox/pulls" || r.URL.Query().Get("state") != "open" {
					t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				var pulls []map[string]any
				for i, pr := range []struct {
					title, branch, created, repo string
					draft, closed                bool
				}{
					{"Default boundary", "ai-flow/weekly", now.Add(-168 * time.Hour).Format(time.RFC3339), "O/Sandbox", true, false},
					{"Override boundary", "ai-flow/short", now.Add(-48 * time.Hour).Format(time.RFC3339), "o/sandbox", true, false},
					{"Just younger", "ai-flow/young", now.Add(-48*time.Hour + time.Second).Format(time.RFC3339), "o/sandbox", true, false},
					{"Ready PR", "ai-flow/ready", now.Add(-200 * time.Hour).Format(time.RFC3339), "o/sandbox", false, false},
					{"Closed draft", "ai-flow/closed", now.Add(-200 * time.Hour).Format(time.RFC3339), "o/sandbox", true, true},
					{"Unrelated draft", "feature/other", now.Add(-200 * time.Hour).Format(time.RFC3339), "o/sandbox", true, false},
					{"Unknown age", "ai-flow/unknown", "", "o/sandbox", true, false},
					{"Fork draft", "ai-flow/weekly", now.Add(-200 * time.Hour).Format(time.RFC3339), "fork/sandbox", true, false},
				} {
					if pr.closed { // GitHub filters these out of state=open responses.
						continue
					}
					pulls = append(pulls, map[string]any{
						"number": i + 1, "title": pr.title, "draft": pr.draft, "created_at": pr.created,
						"head":     map[string]any{"ref": pr.branch, "repo": map[string]string{"full_name": pr.repo}},
						"html_url": fmt.Sprintf("https://github.com/o/sandbox/pull/%d", i+1),
					})
				}
				if err := json.NewEncoder(w).Encode(pulls); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(srv.Close)
			a.GitHub = github.New(srv.URL, "test")

			ctx := context.Background()
			if count, err := a.openPRs(ctx, "sandbox"); err != nil || count != 5 {
				t.Fatalf("open PR cap should count same-repository ai-flow branches only: count=%d, err=%v", count, err)
			}
			att, err := a.attentionAt(ctx, "sandbox", now)
			if err != nil {
				t.Fatal(err)
			}
			if len(att.AgedDrafts) != tc.want || att.Counts.AgedDrafts != tc.want || att.Counts.Total != tc.want {
				t.Errorf("want %d aged drafts in attention: %+v", tc.want, att)
			}
			for i, d := range att.AgedDrafts {
				if d.Number != i+1 || d.Project != "sandbox" || d.Title == "" || d.PRURL != fmt.Sprintf("https://github.com/o/sandbox/pull/%d", i+1) {
					t.Errorf("unexpected attention draft: %+v", d)
				}
			}

			a.writeChangelogs(ctx, now)
			entries, err := a.Engine.Changelog(ctx, "sandbox")
			if err != nil || len(entries) != 1 {
				t.Fatalf("changelog: %v, %v", entries, err)
			}
			md := entries[0].Markdown
			if !strings.Contains(md, "### Aging draft pull requests") || !strings.Contains(md, "Default boundary") || !strings.Contains(md, "https://github.com/o/sandbox/pull/1") {
				t.Errorf("missing aged draft section or PR details:\n%s", md)
			}
			if strings.Contains(md, "Override boundary") != (tc.want == 2) {
				t.Errorf("expected override boundary only with override:\n%s", md)
			}
			for _, title := range []string{"Just younger", "Ready PR", "Closed draft", "Unrelated draft", "Unknown age", "Fork draft"} {
				if strings.Contains(md, title) {
					t.Errorf("unexpected %q in changelog:\n%s", title, md)
				}
			}
		})
	}
}

func TestChangelogSurvivesSlowOpenPullListing(t *testing.T) {
	a, _ := reportApp(t, "unused")
	a.LLM = nil
	cfg := a.Cfg.Current()
	p := cfg.Projects["sandbox"]
	p.Spec.Changelog = &config.ProjectChangelog{}
	cfg.Catalog.Grants[p.Spec.Repo].URL = "https://github.com/o/sandbox.git"
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/sandbox/pulls" {
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()
	a.GitHub = github.New(srv.URL, "test")
	oldProject, oldPulls := changelogProjectTimeout, changelogPullsTimeout
	changelogProjectTimeout, changelogPullsTimeout = 2*time.Second, 250*time.Millisecond
	defer func() { changelogProjectTimeout, changelogPullsTimeout = oldProject, oldPulls }()

	run := releaseRun(t, a, "red", store.RunFailed)
	now := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC)
	mark(t, a, run, map[string]any{"error": "checks failed", "finished_at": now.Add(-24 * time.Hour).UnixMilli()})
	a.writeChangelogs(context.Background(), now)
	if requests.Load() != 1 {
		t.Fatalf("expected one slow GitHub listing, got %d", requests.Load())
	}
	entries := mustChangelog(t, a)
	if len(entries) != 1 || !strings.Contains(entries[0].Markdown, "checks failed") {
		t.Fatalf("slow GitHub listing must not discard the period's run facts: %+v", entries)
	}
}
