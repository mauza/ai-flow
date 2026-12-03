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
	r := h.queue(prFlow)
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
					git add change.txt && git commit --quiet --no-gpg-sign -m 'finished work ` + mark + `'`,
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
	content, err := git("show", ref+":change.txt")
	must(t, err)
	if content != "finished work" {
		t.Fatalf("published branch lost the write step's change: %q", content)
	}

	// Read the actual published head when GitHub would create the PR, not
	// when the runner reports its result.
	const pulls = "/repos/your-org/ai-flow-sandbox/pulls"
	var prHeadMessage string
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
		case req.Method == "GET" && req.URL.Path == pulls:
			fmt.Fprint(w, `[]`)
		case req.Method == "POST" && req.URL.Path == pulls:
			message, err := git("log", "-1", "--format=%B", ref)
			if err != nil {
				t.Error(err)
				http.NotFound(w, req)
				return
			}
			mu.Lock()
			prHeadMessage = message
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
	mu.Unlock()
	if got := h.run(r.ID); got.Status != store.RunSucceeded || got.PRURL == "" || message == "" {
		t.Fatalf("did not reach fake PR creation: status=%s error=%q url=%q head message=%q", got.Status, got.Error, got.PRURL, message)
	}
	if strings.Contains(message, mark) {
		t.Errorf("open_pull_request created a PR with CI-skip marker still in the published head: %q", message)
	}
}
