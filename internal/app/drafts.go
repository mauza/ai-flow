package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

// AttentionDraft is an open ai-flow draft that has exceeded the project's age threshold.
type AttentionDraft struct {
	Project   string `json:"project"`
	Number    int    `json:"number"`
	Title     string `json:"title"`
	PRURL     string `json:"pr_url"`
	CreatedAt int64  `json:"created_at"`
}

// draftStatus uses one GitHub listing for both the open PR count and aged draft
// details. Ownership follows the same branch convention as the scheduler.
func (a *App) draftStatus(ctx context.Context, project string, now time.Time) (int, []AttentionDraft, error) {
	if a.GitHub == nil {
		return 0, nil, nil
	}
	p := a.Cfg.Current().Projects[project]
	if p == nil {
		return 0, nil, nil
	}
	src, err := a.ProductSource(project)
	if err != nil {
		return 0, nil, nil // not a GitHub-backed project
	}
	pulls, err := a.GitHub.OpenPulls(ctx, src.Repo)
	if err != nil {
		return 0, nil, err
	}
	cutoff := now.Add(-p.Spec.Review.EffectiveDraftMaxAge())
	count := 0
	var drafts []AttentionDraft
	for _, pr := range pulls {
		if (pr.State != "" && pr.State != "open") || !strings.HasPrefix(pr.Head.Ref, "ai-flow/") {
			continue
		}
		count++
		if !pr.Draft {
			continue
		}
		if created, err := time.Parse(time.RFC3339, pr.CreatedAt); err == nil && created.Before(cutoff) {
			drafts = append(drafts, AttentionDraft{Project: project, Number: pr.Number, Title: pr.Title,
				PRURL: pr.HTMLURL, CreatedAt: created.UnixMilli()})
		}
	}
	slices.SortStableFunc(drafts, func(x, y AttentionDraft) int { return cmp.Compare(x.CreatedAt, y.CreatedAt) })
	return count, drafts, nil
}
