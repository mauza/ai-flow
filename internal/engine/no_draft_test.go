package engine_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/store"
	"sigs.k8s.io/yaml"
)

func TestProjectNoDraftRuntime(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "create"
		if existing {
			name = "update"
		}
		for _, tc := range []struct {
			name, fields           string
			forbid, refused, draft bool
		}{
			{"default_draft", "      inputs: {draft: 'true'}\n      with: {draft: '${{ inputs.draft }}'}\n", false, false, true},
			{"rendered_draft", "      inputs: {draft: 'true'}\n      with: {draft: '${{ inputs.draft }}'}\n", true, true, true},
			{"unresolved_draft", "      with: {draft: '${{ task.identifier }}'}\n", true, true, false},
			{"omitted_draft", "", true, false, false},
			{"regular_pr", "      with: {draft: false}\n", true, false, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				h := newHarness(t)
				project := h.cfg.Projects["sandbox"]
				project.Spec.Review = nil
				r := h.queue(`  start: pr
  nodes:
    pr:
      uses: preset/open-pull-request
      next: {done: $success}
` + tc.fields)
				// Load the action and project as pinned before the policy changed.
				res, err := h.e.Resolved(h.ctx, r)
				must(t, err)
				if tc.forbid {
					must(t, yaml.UnmarshalStrict([]byte("drafts: false\n"), &project.Spec.Review))
				}
				v, err := h.st.AddVisit(h.ctx, r.ID, "pr", "action")
				must(t, err)

				const repo = "/repos/your-org/ai-flow-sandbox"
				pr := fmt.Sprintf(`{"number":42,"html_url":"https://example.test/o/r/pull/42","draft":%t}`, tc.draft)
				var requests, posts, patches atomic.Int32
				world := (&fakeWorld{}).handler(t)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					requests.Add(1)
					switch req.Method + " " + req.URL.Path {
					case "GET " + repo + "/git/commits/headsha":
						fmt.Fprint(w, `{"message":"clean commit"}`)
					case "GET " + repo + "/pulls":
						if existing {
							fmt.Fprint(w, "["+pr+"]")
						} else {
							fmt.Fprint(w, `[]`)
						}
					case "POST " + repo + "/pulls":
						posts.Add(1)
						var body struct{ Draft bool }
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Draft != tc.draft {
							t.Errorf("expected draft=%t in create payload, got %+v (decode error: %v)", tc.draft, body, err)
						}
						fmt.Fprint(w, pr)
					case "PATCH " + repo + "/pulls/42":
						patches.Add(1)
						fmt.Fprint(w, pr)
					default:
						world.ServeHTTP(w, req)
					}
				}))
				defer api.Close()
				h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New(api.URL, ""))
				// Execute below admission so validation cannot mask a missing
				// runtime guard.
				_, err = engine.RunAction(h.e, h.ctx, r, res, res.Nodes["pr"], v)
				if tc.refused {
					if err == nil || !strings.Contains(strings.ToLower(err.Error()), "draft") {
						t.Errorf("want draft-policy refusal, got %v", err)
					}
					if got := requests.Load(); got != 0 {
						t.Errorf("draft-policy refusal made %d GitHub requests", got)
					}
					return
				}
				must(t, err)
				wantPosts, wantPatches := int32(1), int32(0)
				if existing {
					wantPosts, wantPatches = 0, 1
				}
				if p, u := posts.Load(), patches.Load(); p != wantPosts || u != wantPatches {
					t.Errorf("got POST=%d PATCH=%d, want POST=%d PATCH=%d", p, u, wantPosts, wantPatches)
				}
			})
		}
	}
}

func TestProjectNoDraftRejectsPreviouslySavedFlow(t *testing.T) {
	h := newHarness(t)
	project := h.cfg.Projects["sandbox"]
	project.Spec.Planner.RequirePRMerge = false
	project.Spec.Review = nil
	const src = header + `  start: open_draft
  nodes:
    open_draft: {uses: preset/open-pull-request, with: {draft: true}, next: {done: $success}}
`
	fv := &store.FlowVersion{Name: "f", YAML: src, Project: "sandbox"}
	_, err := h.st.SaveFlow(h.ctx, fv)
	must(t, err)
	_, err = h.e.CreateRun(h.ctx, fv.Name, fv.Version, "")
	must(t, err)

	must(t, yaml.UnmarshalStrict([]byte("drafts: false\n"), &project.Spec.Review))
	if _, err := h.e.CreateRun(h.ctx, fv.Name, fv.Version, ""); err == nil || !strings.Contains(err.Error(), "review.drafts: false") {
		t.Fatalf("new runs of previously saved flows must honor the live policy, got %v", err)
	}
}

func TestProjectNoDraftRejectsResume(t *testing.T) {
	h := newHarness(t)
	h.cfg.Projects["sandbox"].Spec.Review = nil
	// Without GitHub configured, opening the draft fails and can be resumed.
	id := h.flow(header + `  start: pr
  nodes:
    pr: {uses: preset/open-pull-request, with: {draft: true}, next: {done: $success}}
`)
	if r := h.run(id); r.Status != store.RunFailed {
		t.Fatalf("expected failed run, got %s: %s", r.Status, r.Error)
	}
	must(t, yaml.UnmarshalStrict([]byte("drafts: false\n"), &h.cfg.Projects["sandbox"].Spec.Review))
	if _, err := h.e.Resume(h.ctx, id, "", "", "tester"); err == nil || !strings.Contains(err.Error(), "review.drafts: false") {
		t.Fatalf("resume must honor the new project policy, got %v", err)
	}
}
