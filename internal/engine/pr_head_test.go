package engine_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/protocol"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

func TestOpenPullRequestReceivesCIEligibleHead(t *testing.T) {
	const mark = "[skip ci]"
	h := newHarness(t)
	r := h.queue(strings.Replace(prFlow, "{done: $success}", "{done: update}", 1) + `    update:
      type: action
      action: open_pull_request
      next: {done: $success}
`)
	origin := t.TempDir()
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(h.ctx, "git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %v: %w: %s", args, err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	_, err := git("init", "--quiet", "-b", r.Base)
	must(t, err)
	_, err = git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit", "--quiet", "--no-gpg-sign", "--allow-empty", "-m", "base")
	must(t, err)

	// Exercise the real collect-and-publish path, with a local origin and a
	// fake broker that returns a deterministic write step instead of an agent.
	var mu sync.Mutex
	var result protocol.Result
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v1/exchange":
			bundle := protocol.Bundle{
				RunID: r.ID, Node: "work", Visit: 1, Type: "check", Outcomes: []string{"pass"}, TimeoutSeconds: 15,
				Repo: &protocol.RepoAccess{CloneURL: origin, Branch: r.Branch, Base: r.Base, Write: true, AuthorName: "Test", AuthorEmail: "test@example.test"},
				Check: &protocol.CheckSpec{ExitCodes: map[string]string{"0": "pass"}, Run: `
					printf 'finished work\n' > change.txt
					git add change.txt && git commit --quiet --no-gpg-sign -m 'finished work' -m 'details ` + mark + `'`,
				},
			}
			if err := json.NewEncoder(w).Encode(bundle); err != nil {
				t.Error(err)
			}
		case "/v1/result":
			mu.Lock()
			defer mu.Unlock()
			if err := json.NewDecoder(req.Body).Decode(&result); err != nil {
				t.Error(err)
			}
		case "/v1/progress":
		default:
			t.Errorf("unexpected broker request: %s %s", req.Method, req.URL)
			http.NotFound(w, req)
		}
	}))
	defer broker.Close()
	t.Setenv(runner.EnvPodURL, broker.URL)
	t.Setenv(runner.EnvLaunchToken, "fake")
	t.Setenv(runner.EnvWorkDir, t.TempDir())
	must(t, runner.Main(h.ctx))
	mu.Lock()
	published := result
	mu.Unlock()
	if published.Error != "" || published.Outcome != "pass" || published.Commit == "" {
		t.Fatalf("write step did not publish a commit: %+v", published)
	}
	ref := "refs/heads/" + r.Branch
	messageAtPush, err := git("show", "-s", "--format=%B", ref)
	must(t, err)
	if github.CISkipMarker(messageAtPush) != "" {
		t.Fatalf("runner pushed a CI-skipping head: %q", messageAtPush)
	}
	content, err := git("show", ref+":change.txt")
	must(t, err)
	if content != "finished work" {
		t.Fatalf("published branch lost the write step's change: %q", content)
	}

	// Simulate a legacy/external push that predates the runner's push guard.
	tree, err := git("rev-parse", published.Commit+"^{tree}")
	must(t, err)
	legacyHead, err := git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit-tree", tree, "-p", published.Commit, "-m", "legacy update", "-m", mark)
	must(t, err)
	_, err = git("update-ref", ref, legacyHead, published.Commit)
	must(t, err)

	// Read the actual published head when GitHub would create the PR, not
	// when the runner reports its result.
	const repo = "/repos/your-org/ai-flow-sandbox"
	const pulls = repo + "/pulls"
	var prHeadMessage string
	posts, updates, commits := 0, 0, 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "GET" && req.URL.Path == "/repos/your-org/ai-flow-sandbox/branches/"+r.Branch:
			sha, err := git("rev-parse", "--verify", ref)
			if err != nil {
				t.Error(err)
				http.NotFound(w, req)
				return
			}
			fmt.Fprintf(w, `{"commit":{"sha":%q}}`, sha)
		case req.Method == "GET" && strings.HasPrefix(req.URL.Path, repo+"/git/commits/"):
			sha := strings.TrimPrefix(req.URL.Path, repo+"/git/commits/")
			message, err := git("show", "-s", "--format=%B", sha)
			if err != nil {
				t.Error(err)
				http.NotFound(w, req)
				return
			}
			tree, err := git("rev-parse", sha+"^{tree}")
			if err != nil {
				t.Error(err)
				http.NotFound(w, req)
				return
			}
			fmt.Fprintf(w, `{"message":%q,"tree":{"sha":%q}}`, message, tree)
		case req.Method == "POST" && req.URL.Path == repo+"/git/commits":
			mu.Lock()
			commits++
			mu.Unlock()
			var in struct {
				Message, Tree string
				Parents       []string
			}
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil || len(in.Parents) != 1 {
				t.Errorf("invalid commit payload: %+v (%v)", in, err)
				http.Error(w, "invalid commit", 422)
				return
			}
			sha, err := git("-c", "user.name=Test", "-c", "user.email=test@example.test", "commit-tree", in.Tree, "-p", in.Parents[0], "-m", in.Message)
			if err != nil {
				t.Error(err)
				http.Error(w, "commit failed", 422)
				return
			}
			fmt.Fprintf(w, `{"sha":%q}`, sha)
		case req.Method == "PATCH" && req.URL.Path == repo+"/git/"+ref:
			var in struct {
				SHA   string
				Force *bool
			}
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Force == nil || *in.Force {
				t.Errorf("invalid non-force ref update: %+v (%v)", in, err)
				http.Error(w, "invalid ref update", 422)
				return
			}
			if _, err := git("update-ref", ref, in.SHA, legacyHead); err != nil {
				t.Error(err)
				http.Error(w, "ref update failed", 422)
				return
			}
		case req.Method == "GET" && req.URL.Path == pulls:
			mu.Lock()
			defer mu.Unlock()
			if posts == 0 {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `[{"number":42,"html_url":"https://example.test/o/r/pull/42"}]`)
			}
		case req.Method == "POST" && req.URL.Path == pulls:
			message, err := git("log", "-1", "--format=%B", ref)
			if err != nil {
				t.Error(err)
				http.NotFound(w, req)
				return
			}
			mu.Lock()
			prHeadMessage = message
			posts++
			mu.Unlock()
			fmt.Fprint(w, `{"number":42,"html_url":"https://example.test/o/r/pull/42"}`)
		case req.Method == "PATCH" && req.URL.Path == pulls+"/42":
			mu.Lock()
			updates++
			mu.Unlock()
			fmt.Fprint(w, `{"number":42,"html_url":"https://example.test/o/r/pull/42"}`)
		default:
			t.Errorf("unexpected GitHub request: %s %s", req.Method, req.URL)
			http.NotFound(w, req)
		}
	}))
	defer api.Close()
	h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New(api.URL, ""))
	h.e.Tick(h.ctx)
	mu.Lock()
	message := prHeadMessage
	if posts != 1 || updates != 1 || commits != 1 {
		t.Errorf("repeat delivery: posts=%d updates=%d CI commits=%d", posts, updates, commits)
	}
	mu.Unlock()
	if got := h.run(r.ID); got.Status != store.RunSucceeded || got.PRURL == "" || message == "" {
		t.Fatalf("did not reach fake PR creation: status=%s error=%q url=%q head message=%q", got.Status, got.Error, got.PRURL, message)
	}
	if strings.Contains(message, mark) {
		t.Errorf("open_pull_request created a PR with CI-skip marker still in the published head: %q", message)
	}
	parent, err := git("rev-parse", ref+"^")
	must(t, err)
	if parent != legacyHead {
		t.Fatalf("expected one child of %s, got parent %s", legacyHead, parent)
	}
	diff, err := git("diff", "--name-only", legacyHead, ref)
	must(t, err)
	if diff != "" {
		t.Fatalf("CI commit changed the tree: %s", diff)
	}
}

func TestPRRemediationDoesNotPublishAnUnverifiedHead(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wantRefUpdates int
	}{
		{"create fails", 0},
		{"created commit has a different tree", 0},
		{"moves before ref update", 0},
		{"ref update rejected", 1},
		{"moves before PR update", 1},
		{"ref update response lost", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			r := h.queue(prFlow)
			const repo = "/repos/your-org/ai-flow-sandbox"
			var mu sync.Mutex
			head := "marked"
			creates, refUpdates, publishes := 0, 0, 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch req.Method + " " + req.URL.Path {
				case "GET " + repo + "/branches/" + r.Branch:
					fmt.Fprintf(w, `{"commit":{"sha":%q}}`, head)
				case "GET " + repo + "/git/commits/marked":
					fmt.Fprint(w, `{"message":"subject\n\n\nskip-checks: true","tree":{"sha":"tree"}}`)
				case "GET " + repo + "/git/commits/remediated":
					tree := "tree"
					if tc.name == "created commit has a different tree" {
						tree = "wrong-tree"
					}
					fmt.Fprintf(w, `{"message":"clean","tree":{"sha":%q}}`, tree)
				case "POST " + repo + "/git/commits":
					creates++
					if tc.name == "create fails" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if tc.name == "moves before ref update" {
						head = "moved"
					}
					fmt.Fprint(w, `{"sha":"remediated"}`)
				case "PATCH " + repo + "/git/refs/heads/" + r.Branch:
					refUpdates++
					if tc.name == "ref update rejected" {
						head = "moved"
						http.Error(w, "Update is not a fast forward", 422)
						return
					}
					head = "remediated"
					if tc.name == "ref update response lost" {
						w.WriteHeader(http.StatusBadGateway)
					}
				case "GET " + repo + "/pulls":
					if tc.name == "moves before PR update" {
						head = "moved"
					}
					fmt.Fprint(w, `[{"number":42}]`)
				case "PATCH " + repo + "/pulls/42":
					publishes++
					fmt.Fprint(w, `{"number":42,"html_url":"https://example.test/o/r/pull/42"}`)
				default:
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
					http.NotFound(w, req)
				}
			}))
			defer api.Close()
			h.e = engine.New(h.cfg, h.st, h.l, hub.New(), github.New(api.URL, ""))
			h.e.Tick(h.ctx)
			mu.Lock()
			if creates != 1 || refUpdates != tc.wantRefUpdates || publishes != 0 {
				t.Errorf("expected one attempt and no PR publication, got creates=%d ref updates=%d PR writes=%d", creates, refUpdates, publishes)
			}
			mu.Unlock()
			if tc.name == "ref update response lost" {
				h.e.Tick(h.ctx)
				if got := h.run(r.ID); got.Status != store.RunSucceeded {
					t.Fatalf("retry should reconcile with the already remediated head: %+v", got)
				}
				mu.Lock()
				defer mu.Unlock()
				if creates != 1 || refUpdates != 1 || publishes != 1 {
					t.Errorf("retry should only update the PR, got creates=%d ref updates=%d PR writes=%d", creates, refUpdates, publishes)
				}
			}
		})
	}
}
