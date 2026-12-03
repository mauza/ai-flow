package app

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/github"
)

type AgedDraft struct {
	Project   string `json:"project"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	PRURL     string `json:"pr_url"`
	CreatedAt int64  `json:"created_at"`
}

// openFlowPulls uses the scheduler's branch convention and excludes known forks.
func (a *App) openFlowPulls(ctx context.Context, project string) ([]github.OpenPull, error) {
	if a.GitHub == nil {
		return nil, nil
	}
	src, err := a.ProductSource(project)
	if err != nil {
		return nil, nil // not a configured GitHub repository
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	pulls, err := a.GitHub.OpenPulls(ctx, src.Repo)
	if err != nil {
		return nil, fmt.Errorf("listing open pull requests: %w", err)
	}
	return slices.DeleteFunc(pulls, func(p github.OpenPull) bool {
		return !isFlowPull(src.Repo, p)
	}), nil
}

func isFlowPull(repo github.Repo, p github.OpenPull) bool {
	// Keep counting reserved branches if GitHub omits the head repository.
	headRepo := p.Head.Repo.FullName
	return strings.HasPrefix(p.Head.Ref, "ai-flow/") &&
		(headRepo == "" || strings.EqualFold(headRepo, repo.String()))
}

// agedDrafts classifies open ai-flow PRs independently of today's creation policy.
func (a *App) agedDrafts(project string, pulls []github.OpenPull, now time.Time) []AgedDraft {
	p := a.Cfg.Current().Projects[project]
	if len(pulls) == 0 || p == nil {
		return nil
	}
	cutoff := now.Add(-p.EffectiveDraftAttentionAfter())
	var out []AgedDraft
	for _, pr := range pulls {
		if !pr.Draft {
			continue
		}
		created, err := time.Parse(time.RFC3339, pr.CreatedAt)
		if err != nil || created.After(cutoff) {
			continue
		}
		out = append(out, AgedDraft{Project: project, Number: pr.Number, Title: pr.Title, PRURL: pr.HTMLURL, CreatedAt: created.UnixMilli()})
	}
	slices.SortFunc(out, func(x, y AgedDraft) int {
		return cmp.Or(cmp.Compare(x.CreatedAt, y.CreatedAt), cmp.Compare(x.Number, y.Number))
	})
	return out
}
