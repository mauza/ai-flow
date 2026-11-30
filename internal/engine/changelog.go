package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ChangelogEntry is one period of a project's changelog. The app's changelog
// loop writes entries to the store; product/CHANGELOG.md is rendered from them.
type ChangelogEntry struct {
	Start       int64  `json:"start"` // ms, inclusive
	End         int64  `json:"end"`   // ms, exclusive
	Heading     string `json:"heading"`
	Markdown    string `json:"markdown"`
	Committed   bool   `json:"committed,omitempty"` // product/CHANGELOG.md has this entry
	CommitSHA   string `json:"commit_sha,omitempty"`
	CommitTries int    `json:"commit_tries,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

const changelogContextLimit = 2000

func changelogPrefix(project string) string { return "changelog/" + project + "/" }

// ChangelogKey sorts chronologically by period end.
func ChangelogKey(project string, end int64) string {
	return fmt.Sprintf("%s%013d", changelogPrefix(project), end)
}

// Changelog returns a project's changelog entries, newest first.
func (e *Engine) Changelog(ctx context.Context, project string) []ChangelogEntry {
	raw, err := e.store.ListKV(ctx, changelogPrefix(project))
	if err != nil {
		return nil
	}
	var out []ChangelogEntry
	for _, v := range raw {
		var c ChangelogEntry
		if json.Unmarshal([]byte(v), &c) == nil {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(x, y ChangelogEntry) int {
		switch {
		case x.End > y.End:
			return -1
		case x.End < y.End:
			return 1
		}
		return 0
	})
	return out
}

// ChangelogContext is the newest entry as a prompt section, within ~2 KB, so a
// model planning work knows what just happened. Empty when there is none.
func ChangelogContext(entries []ChangelogEntry) string {
	if len(entries) == 0 {
		return ""
	}
	body := strings.TrimSpace(entries[0].Markdown)
	if len(body) > changelogContextLimit {
		body = body[:changelogContextLimit] + "\n… (truncated)"
	}
	return fmt.Sprintf("## Latest project changelog entry (%s)\n\n%s\n\n", entries[0].Heading, body)
}
