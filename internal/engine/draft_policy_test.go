package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

func TestOpenPRNoDraftPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, review, draft             string
		existing, existingDraft, reject bool
	}{
		{"refuse-create", "review: {drafts: false}", "true", false, false, true},
		{"refuse-update", "review: {drafts: false}", "true", true, false, true},
		{"refuse-existing-draft", "review: {drafts: false}", "false", true, true, true},
		{"allow-existing-ready", "review: {drafts: false}", "false", true, false, false},
		{"allow-ready-create", "review: {drafts: false}", "false", false, false, false},
		{"policy-unset", "review: {}", "true", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := &config.Project{}
			if err := yaml.UnmarshalStrict([]byte(tc.review), &p.Spec); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				Projects: map[string]*config.Project{"demo": p},
				Catalog: config.Catalog{Grants: map[string]*config.Grant{
					"demo": {Kind: config.GrantGit, URL: "https://github.com/o/demo"},
				}},
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			run := &store.Run{ID: "run", Project: "demo", Branch: "ai-flow/run", Base: "main"}
			if err := st.CreateRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			const pr = `{"number":7,"html_url":"https://github.com/o/demo/pull/7"}`
			var writes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch {
				case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/repos/o/demo/branches/"):
					fmt.Fprint(w, `{}`)
				case req.Method == http.MethodGet && req.URL.Path == "/repos/o/demo/pulls":
					if tc.existing {
						fmt.Fprintf(w, `[%s,"draft":%t}]`, strings.TrimSuffix(pr, "}"), tc.existingDraft)
					} else {
						fmt.Fprint(w, `[]`)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/repos/o/demo/pulls":
					writes.Add(1)
					var payload struct{ Draft bool }
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Draft != (tc.draft == "true") {
						t.Errorf("expected a creation request with draft=%s, got %t err=%v", tc.draft, payload.Draft, err)
					}
					fmt.Fprint(w, pr)
				case req.Method == http.MethodPatch && req.URL.Path == "/repos/o/demo/pulls/7":
					writes.Add(1)
					fmt.Fprint(w, pr)
				default:
					t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL)
					http.NotFound(w, req)
				}
			}))
			t.Cleanup(srv.Close)
			e := New(cfg, st, nil, nil, github.New(srv.URL, ""))
			// Exercise the action with rendered inputs, independent of validation.
			res := &resolve.Resolved{Project: p, Repo: "demo"}
			got, err := e.openPR(ctx, run, res, nil, map[string]string{"title": "Example", "draft": tc.draft})
			if tc.reject {
				var denied rejection
				if !errors.As(err, &denied) || !strings.Contains(strings.ToLower(err.Error()), "draft") || writes.Load() != 0 || run.PRURL != "" {
					t.Fatalf("want draft policy rejection before any GitHub write; err=%v writes=%d pr_url=%q", err, writes.Load(), run.PRURL)
				}
			} else if err != nil || got == nil || got.outcome != "done" || writes.Load() != 1 || run.PRURL != "https://github.com/o/demo/pull/7" {
				t.Fatalf("expected successful PR write; result=%+v err=%v writes=%d pr_url=%q", got, err, writes.Load(), run.PRURL)
			}
		})
	}
}
