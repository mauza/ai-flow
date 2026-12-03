package github

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

type gitCommit struct {
	Message *string `json:"message"`
	Tree    struct {
		SHA string `json:"sha"`
	} `json:"tree"`
}

func (c *Client) gitCommit(ctx context.Context, r Repo, sha string) (gitCommit, error) {
	var commit gitCommit
	if sha == "" {
		return commit, fmt.Errorf("github: no commit SHA to inspect")
	}
	err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/git/commits/%s", r, url.PathEscape(sha)), nil, &commit)
	if err == nil && commit.Message == nil {
		err = fmt.Errorf("github: commit %s did not include its message", sha)
	}
	return commit, err
}

// CISkipReason inspects ref's full commit message for a GitHub Actions skip
// directive. The repository commits endpoint also accepts named refs.
func (c *Client) CISkipReason(ctx context.Context, r Repo, ref string) (string, error) {
	var out struct {
		Commit gitCommit `json:"commit"`
	}
	if err := c.do(ctx, "GET", fmt.Sprintf("/repos/%s/commits/%s", r, url.PathEscape(ref)), nil, &out); err != nil {
		return "", err
	}
	if out.Commit.Message == nil {
		return "", fmt.Errorf("github: commit %s did not include its message", ref)
	}
	return CISkipMarker(*out.Commit.Message), nil
}

var (
	ciSkipBracket = regexp.MustCompile(`(?i)\[(skip ci|ci skip|no ci|skip actions|actions skip)\]`)
	trailerLine   = regexp.MustCompile(`^[A-Za-z0-9-]+[ \t]*:`)
)

// CISkipMarker returns the first recognized CI-skip directive, if any.
func CISkipMarker(message string) string {
	if marker := ciSkipBracket.FindString(message); marker != "" {
		return marker
	}
	// A skip-checks trailer belongs in the final paragraph, not in the
	// subject or a commit body that happens to discuss the directive.
	lines := strings.Split(strings.TrimRight(message, " \t\r\n"), "\n")
	var marker string
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			return marker
		}
		if !trailerLine.MatchString(line) {
			return ""
		}
		key, value, _ := strings.Cut(line, ":")
		if strings.EqualFold(strings.TrimSpace(key), "skip-checks") && strings.EqualFold(strings.TrimSpace(value), "true") {
			marker = line
		}
	}
	return ""
}

const CITriggerMessage = "Trigger CI for pull request"

// PrepareCIHead leaves clean commits alone and adds a same-tree child to a
// marked head. OpenPR verifies the returned SHA before publishing.
func (c *Client) PrepareCIHead(ctx context.Context, r Repo, branch, head string) (string, error) {
	commit, err := c.gitCommit(ctx, r, head)
	if err != nil {
		return "", err
	}
	if CISkipMarker(*commit.Message) == "" {
		return head, nil
	}
	if commit.Tree.SHA == "" {
		return "", fmt.Errorf("github: commit %s did not include its tree SHA", head)
	}
	next, err := c.createCommit(ctx, r, head, commit.Tree.SHA, CITriggerMessage, nil)
	if err != nil {
		return "", fmt.Errorf("create CI commit for %s: %w", branch, err)
	}
	newCommit, err := c.gitCommit(ctx, r, next)
	if err != nil {
		return "", err
	}
	if newCommit.Tree.SHA != commit.Tree.SHA || CISkipMarker(*newCommit.Message) != "" {
		return "", fmt.Errorf("github: could not verify the CI commit on %s", branch)
	}
	if err := c.verifyBranchHead(ctx, r, branch, head); err != nil {
		return "", err
	}
	if err := c.advanceBranch(ctx, r, branch, next); err != nil {
		return "", fmt.Errorf("append CI commit to %s: %w", branch, err)
	}
	return next, nil
}
