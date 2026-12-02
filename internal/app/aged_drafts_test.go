package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/github"
)

const draftPRBase = "https://github.com/o/demo/pull/"

func testAgedDraftReports(t *testing.T, report func(t *testing.T, a *App, now time.Time, aged bool)) {
	t.Helper()
	a, _ := reportApp(t, "")
	cfg := a.Cfg.Current()
	p := cfg.Projects["sandbox"]
	if err := yaml.UnmarshalStrict([]byte("review: {draft_max_age: 53h}"), &p.Spec); err != nil {
		t.Fatal(err)
	}
	cfg.Catalog.Grants[p.Spec.Repo].URL = "https://github.com/o/demo.git"

	for _, advance := range []time.Duration{0, 2 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			now := time.Now()
			// Advance before starting the HTTP listener: real I/O blocks fake time.
			time.Sleep(advance)
			pull := func(n int, draft bool, head string, age time.Duration) github.OpenPull {
				p := github.OpenPull{Number: n, HTMLURL: fmt.Sprintf("%s%d", draftPRBase, n),
					Title: fmt.Sprintf("Change %d", n), Draft: draft, CreatedAt: now.Add(-age).Format(time.RFC3339)}
				p.Head.Ref = head
				return p
			}
			pulls := []github.OpenPull{
				pull(71, true, "ai-flow/aging", 52*time.Hour),
				pull(72, true, "ai-flow/fresh", time.Hour),
				pull(73, false, "ai-flow/ready", 96*time.Hour),
				pull(74, true, "feature/foreign", 96*time.Hour),
				pull(75, true, "ai-flow/closed", 96*time.Hour),
				pull(76, true, "ai-flow/unknown-age", 96*time.Hour),
			}
			pulls[4].State = "closed"
			pulls[5].CreatedAt = "unknown"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/repos/o/demo/pulls" || r.URL.Query().Get("state") != "open" {
					t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				if err := json.NewEncoder(w).Encode(pulls); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			a.GitHub = github.New(srv.URL, "")
			report(t, a, time.Now(), advance > 0)
		})
	}
}

func assertAgedDraftReport(t *testing.T, text string, aged bool) {
	t.Helper()
	if got := strings.Contains(text, draftPRBase+"71"); got != aged {
		t.Errorf("aged draft PR #71 reported = %t, want %t; report: %s", got, aged, text)
	}
	for _, id := range []string{"72", "73", "74", "75", "76"} {
		if strings.Contains(text, draftPRBase+id) {
			t.Errorf("ineligible PR #%s should not be reported: %s", id, text)
		}
	}
}

func TestAttentionReportsAgedOpenDrafts(t *testing.T) {
	testAgedDraftReports(t, func(t *testing.T, a *App, _ time.Time, aged bool) {
		rep, err := a.Attention(t.Context(), "sandbox")
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		assertAgedDraftReport(t, string(data), aged)
		summary := &ProjectSummary{Attention: rep}
		assertAgedDraftReport(t, RenderDigestMarkdown(summary), aged)
		assertAgedDraftReport(t, RenderDigestHTML(summary), aged)
		want := 0
		if aged {
			want = 1
		}
		if rep.Counts.Total != want {
			t.Errorf("attention total = %d, want %d", rep.Counts.Total, want)
		}
	})
}

func TestChangelogReportsAgedOpenDrafts(t *testing.T) {
	testAgedDraftReports(t, func(t *testing.T, a *App, now time.Time, aged bool) {
		// No runs in the period: the draft must come from current GitHub state.
		e, err := a.buildChangelogEntry(t.Context(), "sandbox", config.ProjectChangelog{}, now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		assertAgedDraftReport(t, e.Markdown, aged)
	})
}
