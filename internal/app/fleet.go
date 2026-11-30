package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

// fleetBudget bounds the rendered evidence, so it fits a task brief.
const fleetBudget = 12 << 10

// fleetItem is one line of evidence. Impact orders trimming: the lowest goes
// first when the section is over budget.
type fleetItem struct {
	text   string
	impact int
}

type fleetSection struct {
	title string
	items []fleetItem
	note  string // shown when there are no items, or why the section is incomplete
}

var limitFailure = regexp.MustCompile(`(?i)quota|rate.?limit|usage limit|limit reached|exhausted|too many requests|\b429\b`)

// ParseWindow reads a window such as "7d" or "36h".
func ParseWindow(s string) (time.Duration, error) {
	var w flow.Duration
	if err := json.Unmarshal([]byte(strconv.Quote(s)), &w); err != nil {
		return 0, err
	}
	if w.Duration < time.Hour || w.Duration > 90*24*time.Hour {
		return 0, fmt.Errorf("window %q must be between 1h and 90d", s)
	}
	return w.Duration, nil
}

func windowLabel(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return fmt.Sprintf("%dh", d/time.Hour)
}

func ageLabel(ms, now int64) string {
	d := time.Duration(max(now-ms, 0)) * time.Millisecond
	if d >= 48*time.Hour {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return fmt.Sprintf("%dh", d/time.Hour)
}

// FleetEvidence is the markdown a self-improvement task starts from: what went
// wrong across all projects in the window, worst first, within fleetBudget.
func (a *App) FleetEvidence(ctx context.Context, window time.Duration) (string, error) {
	return a.fleetEvidence(ctx, window, time.Now())
}

func (a *App) fleetEvidence(ctx context.Context, window time.Duration, now time.Time) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	nowMs := now.UnixMilli()
	runs, err := a.finishedRuns(ctx, "", nowMs-window.Milliseconds(), nowMs+1)
	if err != nil {
		return "", err
	}
	prs, prNote := a.fleetPulls(ctx)
	openByURL := map[string]fleetPull{}
	for _, p := range prs {
		openByURL[p.url] = p
	}

	type group struct {
		cause, excerpt, node string
		quota                bool
		ids, projects        []string
		count                int
	}
	groups := map[string]*group{}
	var unshipped, rolledBack []fleetItem
	seenPR := map[string]bool{}
	for _, run := range runs { // newest first
		result, err := a.runResult(ctx, run)
		if err != nil {
			return "", err
		}
		switch {
		case result == ResultFailed:
			key := failureCause(run.Error)
			g := groups[key]
			if g == nil {
				first, _, _ := strings.Cut(strings.TrimSpace(run.Error), "\n")
				g = &group{cause: key, excerpt: oneLineClip(first, 160), node: run.CurrentNode, quota: limitFailure.MatchString(run.Error)}
				groups[key] = g
			}
			g.count++
			if len(g.ids) < 5 {
				g.ids = append(g.ids, run.ID)
			}
			if !slices.Contains(g.projects, run.Project) {
				g.projects = append(g.projects, run.Project)
			}
		case result == ResultRolledBack:
			rolledBack = append(rolledBack, fleetItem{fmt.Sprintf("%s run %s: %s", run.Project, run.ID, oneLineClip(cmpOr(run.Error, "rolled back after the release degraded"), 200)), 1000})
		case result == ResultPROpen && run.Status == store.RunSucceeded && run.PRURL != "" && !seenPR[run.PRURL]:
			seenPR[run.PRURL] = true
			p, open := openByURL[run.PRURL]
			if a.GitHub != nil && prNote == "" && !open {
				continue // merged or closed since
			}
			state := "state unknown"
			if open {
				state = "open"
				if p.draft {
					state = "open draft"
				}
			}
			days := int((nowMs - run.FinishedAt) / (24 * 3600 * 1000))
			unshipped = append(unshipped, fleetItem{fmt.Sprintf("%s run %s ended at %s (%s), finished %s ago", run.Project, run.ID, run.PRURL, state, ageLabel(run.FinishedAt, nowMs)), 200 + days})
		}
	}
	var failed, limits []fleetItem
	for _, g := range slices.SortedFunc(maps.Values(groups), func(x, y *group) int {
		if x.count != y.count {
			return y.count - x.count
		}
		return strings.Compare(x.cause, y.cause)
	}) {
		slices.Sort(g.projects)
		line := fmt.Sprintf("%d run(s) in %s, node %s: %s (e.g. `%s`); runs %s", g.count, strings.Join(g.projects, ", "), cmpOr(g.node, "?"), g.cause, g.excerpt, strings.Join(g.ids, ", "))
		if g.quota {
			limits = append(limits, fleetItem{line, 800 + g.count})
		} else {
			failed = append(failed, fleetItem{line, 500 + g.count})
		}
	}
	rolledBack = append(rolledBack, a.fleetReverted(ctx, nowMs-window.Milliseconds(), nowMs+1)...)

	secs := []fleetSection{
		{title: "Failed runs by cause", items: failed, note: "none"},
		{title: "Failed on limits or quota", items: limits, note: "none"},
		{title: "Succeeded but not shipped", items: unshipped, note: cmpOr(prNote, "none")},
		{title: "Rolled back or reverted", items: rolledBack, note: "none"},
		{title: "Schedules held or skipped", items: a.fleetSchedules(ctx, nowMs), note: "none"},
		{title: "Open ai-flow pull requests", items: fleetPullItems(prs, nowMs), note: cmpOr(prNote, "none")},
		{title: "Needs attention", items: a.fleetAttention(ctx), note: "none"},
		{title: "Quota", items: a.fleetQuota(ctx, nowMs), note: "not tracked"},
		{title: "Latest changelog entry per project", items: a.fleetChangelogs(ctx), note: "none"},
	}
	return renderFleet(windowLabel(window), secs, fleetBudget), nil
}

// renderFleet drops the lowest-impact items (the latest of equals) until the
// markdown fits budget, and says what it dropped.
func renderFleet(window string, secs []fleetSection, budget int) string {
	render := func(trimmed map[string]int) string {
		var b strings.Builder
		fmt.Fprintf(&b, "## Fleet evidence (%s)\n\nFacts from the control plane's own records across all projects, worst first.\n", window)
		for _, s := range secs {
			fmt.Fprintf(&b, "\n### %s\n\n", s.title)
			if len(s.items) == 0 {
				b.WriteString("- " + s.note + "\n")
			}
			for _, it := range s.items {
				b.WriteString("- " + it.text + "\n")
			}
		}
		if len(trimmed) > 0 {
			var parts []string
			for _, k := range slices.Sorted(maps.Keys(trimmed)) {
				parts = append(parts, fmt.Sprintf("%d from %s", trimmed[k], k))
			}
			fmt.Fprintf(&b, "\n_Trimmed to fit %d KB, lowest impact first: %s._\n", budget>>10, strings.Join(parts, ", "))
		}
		return b.String()
	}
	trimmed := map[string]int{}
	out := render(trimmed)
	for len(out) > budget {
		si, ii, low := -1, -1, 0
		for i, s := range secs {
			for j, it := range s.items {
				if si < 0 || it.impact < low || (it.impact == low && (i > si || (i == si && j > ii))) {
					si, ii, low = i, j, it.impact
				}
			}
		}
		if si < 0 {
			return clip(out, budget)
		}
		secs[si].items = slices.Delete(secs[si].items, ii, ii+1)
		trimmed[secs[si].title]++
		out = render(trimmed)
	}
	return out
}

// fleetReverted lists ledger entries marked reverted in the window.
func (a *App) fleetReverted(ctx context.Context, start, end int64) []fleetItem {
	var out []fleetItem
	for _, name := range slices.Sorted(maps.Keys(a.Cfg.Current().Projects)) {
		for _, it := range a.Engine.Ledger(ctx, name) {
			if it.Status == engine.LedgerReverted && it.UpdatedAt >= start && it.UpdatedAt < end {
				out = append(out, fleetItem{fmt.Sprintf("%s reverted: %s: %s", name, oneLineClip(it.Title, 100), oneLineClip(cmpOr(it.Summary, it.Evidence), 160)), 900})
			}
		}
	}
	return out
}

func (a *App) fleetSchedules(ctx context.Context, nowMs int64) []fleetItem {
	var out []fleetItem
	for _, sv := range a.ListSchedules(ctx, "") {
		if !sv.Enabled {
			continue
		}
		var why string
		switch {
		case sv.Paused:
			why = "paused"
		case sv.PacingMode == quota.ModeHold:
			why = "quota hold: " + oneLineClip(sv.PacingReason, 160)
		case sv.State.LastStatus == "skipped" || sv.State.LastStatus == "error":
			why = sv.State.LastStatus + ": " + oneLineClip(sv.State.LastReason, 160)
		default:
			continue
		}
		since := "never started"
		if sv.State.LastRunAt > 0 {
			since = "last started " + ageLabel(sv.State.LastRunAt, nowMs) + " ago"
		}
		out = append(out, fleetItem{fmt.Sprintf("%s/%s (%s): %s", sv.Project, sv.Name, since, why), 600})
	}
	return out
}

// fleetPull is an open ai-flow pull request with what GitHub told us.
type fleetPull struct {
	project, url, title string
	number              int
	draft               bool
	createdMs           int64
	mergeable, checks   string // empty when unknown
}

func (a *App) fleetPulls(ctx context.Context) ([]fleetPull, string) {
	if a.GitHub == nil {
		return nil, "GitHub is not configured; pull request state unknown"
	}
	var out []fleetPull
	note := ""
	for _, name := range slices.Sorted(maps.Keys(a.Cfg.Current().Projects)) {
		src, err := a.ProductSource(name)
		if err != nil {
			continue
		}
		list, err := a.GitHub.OpenPulls(ctx, src.Repo)
		if err != nil {
			slog.Warn("fleet evidence: listing pull requests", "project", name, "err", err)
			note = "pull requests of some projects could not be read"
			continue
		}
		for _, p := range list {
			if !strings.HasPrefix(p.Head.Ref, "ai-flow/") {
				continue
			}
			fp := fleetPull{project: name, url: p.HTMLURL, title: p.Title, number: p.Number, draft: p.Draft}
			if t, err := time.Parse(time.RFC3339, p.CreatedAt); err == nil {
				fp.createdMs = t.UnixMilli()
			}
			fp.mergeable, fp.checks = a.pullState(ctx, src.Repo, p)
			out = append(out, fp)
		}
	}
	slices.SortStableFunc(out, func(x, y fleetPull) int { return int(x.createdMs - y.createdMs) }) // oldest first
	return out, note
}

// pullState reads the merge state and check summary, leaving out what GitHub
// would not give.
func (a *App) pullState(ctx context.Context, repo github.Repo, p github.OpenPull) (mergeable, checks string) {
	if st, err := a.GitHub.PR(ctx, repo, p.Number); err == nil {
		switch {
		case st.MergeableState == "dirty":
			mergeable = "conflicting"
		case st.Mergeable != nil && *st.Mergeable:
			mergeable = "mergeable"
		case st.Mergeable != nil:
			mergeable = "not mergeable (" + st.MergeableState + ")"
		}
	}
	if cs, err := a.GitHub.Checks(ctx, repo, p.Head.SHA); err == nil {
		bad := 0
		for _, c := range cs {
			if c.Done && !c.OK {
				bad++
			}
		}
		checks = "no checks ran"
		if len(cs) > 0 {
			checks = fmt.Sprintf("%d check(s), %d failing", len(cs), bad)
		}
	}
	return mergeable, checks
}

func fleetPullItems(prs []fleetPull, nowMs int64) []fleetItem {
	var out []fleetItem
	for _, p := range prs {
		parts := []string{fmt.Sprintf("%s #%d %s", p.project, p.number, oneLineClip(p.title, 80))}
		if p.createdMs > 0 {
			parts = append(parts, "open "+ageLabel(p.createdMs, nowMs))
		}
		if p.draft {
			parts = append(parts, "draft")
		}
		parts = append(parts, p.mergeable, p.checks)
		impact := 100
		if p.mergeable == "conflicting" {
			impact = 300
		}
		out = append(out, fleetItem{strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), ", ") + " " + p.url, impact})
	}
	return out
}

func (a *App) fleetAttention(ctx context.Context) []fleetItem {
	rep, err := a.Attention(ctx, "")
	if err != nil {
		return []fleetItem{{"attention could not be read: " + err.Error(), 1}}
	}
	var out []fleetItem
	for _, p := range rep.Proposals {
		out = append(out, fleetItem{fmt.Sprintf("pending improvement proposal %s on %s:%s: %s", p.ID, p.TargetKind, p.Target, oneLineClip(p.Title, 120)), 400})
	}
	for _, g := range rep.Gates {
		out = append(out, fleetItem{fmt.Sprintf("gate waiting: %s run %s at %s", g.Project, g.RunID, g.Node), 350})
	}
	for _, s := range rep.ShippedUnmarked {
		out = append(out, fleetItem{fmt.Sprintf("shipped, card not marked done: %s %s/%s %s (run %s)", s.Project, s.MapID, s.UserTaskID, oneLineClip(s.Title, 80), s.RunID), 150})
	}
	return out
}

func (a *App) fleetQuota(ctx context.Context, nowMs int64) []fleetItem {
	if a.Quota == nil {
		return nil
	}
	var out []fleetItem
	for _, u := range a.Quota.Snapshot(ctx).Upstreams {
		line := fmt.Sprintf("%s: mode %s", u.Name, u.Mode)
		impact := 50
		if u.ExhaustedUntil > nowMs {
			line += ", exhausted until " + time.UnixMilli(u.ExhaustedUntil).UTC().Format("2006-01-02 15:04 UTC")
			impact = 700
		} else if u.Mode == quota.ModeHold || u.Mode == quota.ModeThrottle {
			impact = 400
		}
		if u.Reason != "" && u.Mode != quota.ModeNormal {
			line += " (" + oneLineClip(u.Reason, 120) + ")"
		}
		out = append(out, fleetItem{line, impact})
	}
	return out
}

func (a *App) fleetChangelogs(ctx context.Context) []fleetItem {
	var out []fleetItem
	for _, name := range slices.Sorted(maps.Keys(a.Cfg.Current().Projects)) {
		entries, err := a.Engine.Changelog(ctx, name)
		if err != nil || len(entries) == 0 {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(entries[0].Markdown), "\n")
		out = append(out, fleetItem{fmt.Sprintf("%s (%s): %s", name, entries[0].Heading, oneLineClip(first, 200)), 10})
	}
	return out
}
