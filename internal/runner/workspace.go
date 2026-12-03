package runner

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/protocol"
)

// git runs a git command in dir. The grant token is passed per command and
// never written to .git/config, so tools run by the agent can't pick it up.
func (r *Runner) git(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-c", "http.extraHeader=Authorization: Bearer " + r.b.Grant, "-c", "credential.helper="}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func (r *Runner) prepareRepo(ctx context.Context) (string, error) {
	ra := r.b.Repo
	dir := filepath.Join(r.work, "repo")
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		// Retried pod on a reused volume: start clean.
		os.RemoveAll(dir)
	}
	if _, err := r.git(ctx, r.work, "clone", "--quiet", "--no-tags", ra.CloneURL, dir); err != nil {
		return "", err
	}
	for _, kv := range [][2]string{{"user.name", ra.AuthorName}, {"user.email", ra.AuthorEmail}, {"advice.detachedHead", "false"}} {
		if _, err := r.git(ctx, dir, "config", kv[0], kv[1]); err != nil {
			return "", err
		}
	}
	if _, err := r.git(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+ra.Branch); err == nil {
		_, err = r.git(ctx, dir, "checkout", "--quiet", "-B", ra.Branch, "origin/"+ra.Branch)
		return dir, err
	}
	if _, err := r.git(ctx, dir, "checkout", "--quiet", "-B", ra.Branch, "origin/"+ra.Base); err != nil {
		return "", fmt.Errorf("base branch %q: %w", ra.Base, err)
	}
	return dir, nil
}

func (r *Runner) commitAndPush(ctx context.Context, res *protocol.Result) (string, error) {
	status, err := r.git(ctx, r.repo, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if status != "" {
		if _, err := r.git(ctx, r.repo, "add", "-A"); err != nil {
			return "", err
		}
		subject := firstLine(res.Summary)
		if subject == "" {
			subject = "changes"
		}
		msg := fmt.Sprintf("%s: %s\n\nFlow-Run: %s\nFlow-Node: %s#%d\nFlow-Outcome: %s\n",
			r.b.Node, truncate(subject, 72), r.b.RunID, r.b.Node, r.b.Visit, res.Outcome)
		if _, err := r.git(ctx, r.repo, "commit", "--quiet", "--no-verify", "-m", msg); err != nil {
			return "", err
		}
	}
	// Push whenever the local branch is ahead (the agent may have committed itself).
	ahead := true
	if _, err := r.git(ctx, r.repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+r.b.Repo.Branch); err == nil {
		n, _ := r.git(ctx, r.repo, "rev-list", "--count", "origin/"+r.b.Repo.Branch+"..HEAD")
		ahead = n != "0"
	} else {
		n, _ := r.git(ctx, r.repo, "rev-list", "--count", "origin/"+r.b.Repo.Base+"..HEAD")
		ahead = n != "0"
	}
	sha, err := r.git(ctx, r.repo, "rev-parse", "HEAD")
	if err != nil || !ahead {
		return "", err
	}
	// A push also updates any open PR. Preserve the original commit and
	// publish a same-tree child if its message would skip CI.
	message, err := r.git(ctx, r.repo, "show", "-s", "--format=%B", sha)
	if err != nil {
		return "", err
	}
	if github.CISkipMarker(message) != "" {
		sha, err = r.git(ctx, r.repo, "commit-tree", sha+"^{tree}", "-p", sha, "-m", github.CITriggerMessage)
		if err != nil {
			return "", fmt.Errorf("prepare CI head: %w", err)
		}
		if sha == "" {
			return "", fmt.Errorf("prepare CI head: git returned no commit SHA")
		}
	}
	if err := r.push(ctx, sha); err != nil {
		return "", err
	}
	return sha, nil
}

// pushRetryDelay spaces push attempts; the git proxy lives in the control
// plane, which is briefly unreachable while it restarts.
var pushRetryDelay = func(attempt int) time.Duration { return time.Duration(attempt) * 10 * time.Second }

// push publishes the inspected SHA, not the mutable local HEAD, and retries
// while the git proxy is unreachable. A rejected push is not retried.
func (r *Runner) push(ctx context.Context, sha string) error {
	var err error
	for attempt := 1; attempt <= 6; attempt++ {
		_, err = r.git(ctx, r.repo, "push", "--quiet", "origin", sha+":refs/heads/"+r.b.Repo.Branch)
		if err == nil || strings.Contains(err.Error(), "rejected") || ctx.Err() != nil {
			return err
		}
		r.progress(fmt.Sprintf("Push failed (%v); retrying", firstLine(err.Error())))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pushRetryDelay(attempt)):
		}
	}
	return err
}

// pushUnfinished saves a failed agent step's work on the run branch, so a
// retry or resume continues from it instead of starting over. A Sol implement
// step stopped by its token cap on web-games had built most of a game; all of
// it was discarded with the pod.
func (r *Runner) pushUnfinished(ctx context.Context, res *protocol.Result) {
	if r.repo == "" || r.b.Repo == nil || !r.b.Repo.Write ||
		strings.HasPrefix(res.Error, "push: ") || strings.HasPrefix(res.Error, "workspace: ") {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r.progress("Saving unfinished work")
	sha, err := r.commitAndPush(ctx, &protocol.Result{Summary: "unfinished (" + firstLine(res.Error) + ")", Outcome: "none"})
	if err != nil {
		slog.Warn("push unfinished work", "err", err)
		return
	}
	if sha != "" {
		res.Error += fmt.Sprintf(" (unfinished work pushed to %s at %.8s; a retry or resume continues from it)", r.b.Repo.Branch, sha)
	}
}

func (r *Runner) diffStat(ctx context.Context) (*protocol.DiffStat, error) {
	out, err := r.git(ctx, r.repo, "diff", "--numstat", "origin/"+r.b.Repo.Base+"...HEAD")
	if err != nil {
		return nil, err
	}
	d := &protocol.DiffStat{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		d.FilesChanged++
		a, _ := strconv.Atoi(f[0])
		rm, _ := strconv.Atoi(f[1])
		d.LinesAdded += a
		d.LinesRemoved += rm
	}
	d.LinesChanged = d.LinesAdded + d.LinesRemoved
	return d, nil
}

// branchDiff returns the diff of the run branch against its base, truncated.
func (r *Runner) branchDiff(ctx context.Context, max int) (string, bool) {
	if r.repo == "" {
		return "", false
	}
	out, err := r.git(ctx, r.repo, "diff", "origin/"+r.b.Repo.Base+"...HEAD")
	if err != nil {
		return "", false
	}
	if len(out) > max {
		return out[:max] + "\n… (diff truncated)", true
	}
	return out, false
}

// diffStatSummary returns `git diff --stat` for the branch against its base.
func (r *Runner) diffStatSummary(ctx context.Context) string {
	if r.repo == "" {
		return ""
	}
	out, err := r.git(ctx, r.repo, "diff", "--stat", "origin/"+r.b.Repo.Base+"...HEAD")
	if err != nil {
		return ""
	}
	return out
}

// modifiedTrackedFiles lists tracked files modified in the working tree.
func (r *Runner) modifiedTrackedFiles(ctx context.Context) []string {
	if r.repo == "" {
		return nil
	}
	out, err := r.git(ctx, r.repo, "diff", "--name-only")
	if err != nil || strings.TrimSpace(out) == "" {
		return nil
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			files = append(files, s)
		}
	}
	return files
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
