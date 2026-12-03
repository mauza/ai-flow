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
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/resolve"
	"sigs.k8s.io/yaml"
)

func TestProjectNoDraftRuntime(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "create"
		if existing {
			name = "update"
		}
		for _, forbid := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/forbid=%t", name, forbid), func(t *testing.T) {
				h := newHarness(t)
				project := h.cfg.Projects["sandbox"]
				project.Spec.Review = nil
				// Render draft from an input so the action must check the
				// effective value, not the raw YAML.
				const src = `  start: pr
  nodes:
    pr:
      uses: preset/open-pull-request
      inputs: {draft: 'true'}
      with: {draft: '${{ inputs.draft }}'}
      next: {done: $success}
`
				r := h.queue(src)
				if forbid {
					// Decode permissively so main reaches the behavior assertion
					// before the project policy field exists.
					must(t, yaml.Unmarshal([]byte("drafts: false\n"), &project.Spec.Review))
				}
				f, err := flow.Parse([]byte(header + src))
				must(t, err)
				res := resolve.Resolve(f, h.cfg)
				v, err := h.st.AddVisit(h.ctx, r.ID, "pr", "action")
				must(t, err)

				const repo = "/repos/your-org/ai-flow-sandbox"
				const pr = `{"number":42,"html_url":"https://example.test/o/r/pull/42","draft":true}`
				var posts, patches atomic.Int32
				world := (&fakeWorld{}).handler(t)
				api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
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
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil || !body.Draft {
							t.Errorf("expected a draft create payload, got %+v (decode error: %v)", body, err)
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
				if forbid {
					if err == nil || !strings.Contains(strings.ToLower(err.Error()), "draft") {
						t.Errorf("want draft-policy refusal, got %v", err)
					}
					if p, u := posts.Load(), patches.Load(); p != 0 || u != 0 {
						t.Errorf("draft-policy refusal must precede GitHub PR writes; got POST=%d PATCH=%d", p, u)
					}
					return
				}
				must(t, err)
				wantPosts, wantPatches := int32(1), int32(0)
				if existing {
					wantPosts, wantPatches = 0, 1
				}
				if p, u := posts.Load(), patches.Load(); p != wantPosts || u != wantPatches {
					t.Errorf("policy unset: got POST=%d PATCH=%d, want POST=%d PATCH=%d", p, u, wantPosts, wantPatches)
				}
			})
		}
	}
}
