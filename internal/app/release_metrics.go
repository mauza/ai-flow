package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/store"
)

type ReleaseMetrics struct {
	Merged, Rollbacks, Restorations, Reverts, Verified, Live7d int64
}

type releaseTarget struct{ project, repo, branch string }
type mergeKey struct {
	project, repo string
	number        int
}
type rollbackKey struct {
	project, repo string
	id            int64
}
type releaseMerge struct {
	key           mergeKey
	target        releaseTarget
	sha, reverts  string
	at            int64
	authoritative bool
}

type releaseObservation struct {
	target    releaseTarget
	kind, sha string
	merge     mergeKey
	rollback  rollbackKey
	at        int64
	runID     string
}

type releaseEvidence struct {
	merges       map[mergeKey]releaseMerge
	observations []releaseObservation
}

type releaseOutput struct {
	Number                                        int
	SHA, Repository, Base, Version, Previous, URL string
	MergedAt                                      int64  `json:"merged_at"`
	RevertsSHA                                    string `json:"reverts_sha"`
	WorkflowID                                    int64  `json:"workflow_run_id"`
	ExpectedSHA                                   string `json:"expected_sha"`
	RestoredBaseline                              bool   `json:"restored_baseline"`
	Polls                                         int
}

func repoIdentity(cfg *config.Config, grant string) string {
	if g := cfg.Catalog.Grants[grant]; g != nil {
		if r, err := github.ParseRepoURL(g.URL); err == nil {
			return r.Canonical()
		}
	}
	return ""
}

func prFromURL(raw string) int {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return 0
	}
	p, n, ok := strings.Cut(strings.TrimSuffix(u.Path, "/"), "/pull/")
	if !ok || p == "" {
		return 0
	}
	i, _ := strconv.Atoi(n)
	return i
}

func sameReleaseSHA(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	return a != "" && b != "" && (a == b || (len(a) >= 7 && len(b) >= 7 && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a))))
}

func (a *App) collectReleaseEvidence(ctx context.Context, cfg *config.Config) (releaseEvidence, error) {
	e := releaseEvidence{merges: map[mergeKey]releaseMerge{}}
	if a.Engine == nil {
		return e, nil
	}
	// No UI pagination cap. The scan only reads local evidence, never providers.
	for project := range cfg.Projects {
		runs, err := a.Store.ListRuns(ctx, store.RunFilter{Project: project, Limit: -1})
		if err != nil {
			return e, err
		}
		for _, r := range runs {
			res, err := a.Engine.PinnedResolved(ctx, r)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return e, err
			}
			repo := repoIdentity(cfg, res.Repo)
			var branch string
			if res.Project != nil && res.Project.Spec.Deploy != nil {
				branch = res.Project.Spec.Deploy.Branch
			}
			vs, err := a.Store.Visits(ctx, r.ID)
			if err != nil {
				return e, err
			}
			var original releaseMerge
			var prepared, version, previous string
			var revertPR int
			var rollback rollbackKey
			for _, v := range vs {
				n := res.Nodes[v.Node]
				if n == nil || v.Status != store.VisitSucceeded || v.FinishedAt == 0 {
					continue
				}
				if engine.PreparedRevert(res, v, original.sha) {
					prepared, revertPR = v.CommitSHA, 0
				} else if v.CommitSHA != "" && !strings.EqualFold(v.CommitSHA, prepared) {
					prepared, revertPR = "", 0
				}
				if n.Action == "" {
					continue
				}
				var out releaseOutput
				_ = json.Unmarshal(v.Outputs, &out)
				legacyIdentity := out.Repository == ""
				if legacyIdentity {
					out.Repository = repo
					if n.Action == "merge_pull_request" {
						if parsed, _, ok := parsePRURL(out.URL); ok {
							out.Repository = parsed.Canonical()
						}
					}
				}
				out.Repository = strings.ToLower(out.Repository)
				if out.Base == "" {
					out.Base = r.Base
				}
				target := releaseTarget{project, out.Repository, branch}
				obs := releaseObservation{target: target, at: v.FinishedAt, runID: r.ID}
				switch n.Action {
				case "open_pull_request":
					if v.Outcome == "done" && prepared != "" {
						revertPR = out.Number
						if revertPR == 0 {
							revertPR = prFromURL(out.URL)
						}
					}
				case "merge_pull_request":
					if v.Outcome != "merged" || out.Repository == "" {
						continue
					}
					if out.Number == 0 {
						out.Number = prFromURL(out.URL)
					}
					if out.Number <= 0 {
						continue
					}
					if branch != out.Base {
						target.branch = ""
					}
					key := mergeKey{project, out.Repository, out.Number}
					m := releaseMerge{key: key, target: target, sha: strings.ToLower(out.SHA), reverts: out.RevertsSHA, at: out.MergedAt, authoritative: out.MergedAt > 0}
					if !m.authoritative {
						m.at = v.FinishedAt
					}
					// Legacy runs have a prepared commit + a recorded opening of this PR
					// after that preset. New action records use the confirmed PR head.
					if legacyIdentity && !m.authoritative && out.RevertsSHA == "" && prepared != "" && revertPR == out.Number &&
						original.target == target && target.branch != "" && original.key != key {
						m.reverts = original.sha
					}
					old, ok := e.merges[key]
					if m.reverts == "" {
						m.reverts = old.reverts
					}
					if m.sha == "" {
						m.sha = old.sha
					}
					if !ok || (m.authoritative && !old.authoritative) || (m.authoritative == old.authoritative && m.at < old.at) {
						e.merges[key] = m
					}
					if m.reverts != "" && e.merges[key].reverts == "" {
						saved := e.merges[key]
						saved.reverts = m.reverts
						e.merges[key] = saved
					}
					original = m
					prepared, version, previous, revertPR, rollback = "", "", "", 0, rollbackKey{}
				case "rollback_deploy":
					if v.Outcome != "rolled_back" || out.Repository == "" {
						continue
					}
					id := out.WorkflowID
					if id == 0 {
						raw, err := a.Store.GetKV(ctx, fmt.Sprintf("dispatch/%s/%d", r.ID, v.Seq))
						if err != nil && !errors.Is(err, store.ErrNotFound) {
							return e, err
						}
						_, raw, _ = strings.Cut(raw, ":")
						id, _ = strconv.ParseInt(raw, 10, 64)
					}
					if id <= 0 {
						continue
					}
					rollback = rollbackKey{project, out.Repository, id}
					previous = out.Previous
					obs.kind, obs.rollback, obs.sha = "rollback", rollback, out.SHA
					if obs.sha == "" {
						obs.sha = original.sha
					}
					e.observations = append(e.observations, obs)
				case "wait_for_deploy":
					if target.branch == "" || target.repo == "" {
						continue
					}
					if v.Outcome == "deployed" && out.RestoredBaseline {
						// Probes may restore different versions; the last probe's
						// version is not evidence of a single live artifact.
						obs.kind, obs.rollback = "restored", rollback
						e.observations = append(e.observations, obs)
						version = ""
						continue
					}
					if v.Outcome != "deployed" || out.Version == "" || (out.ExpectedSHA != "" && !sameReleaseSHA(out.ExpectedSHA, out.Version)) {
						obs.kind, obs.sha = "unknown", original.sha
						if out.ExpectedSHA != "" {
							obs.sha = out.ExpectedSHA
						}
						e.observations = append(e.observations, obs)
						version = ""
						continue
					}
					version = out.Version
					obs.kind, obs.sha = "live", version
					if previous != "" && sameReleaseSHA(previous, version) {
						obs.rollback = rollback
					}
					e.observations = append(e.observations, obs)
				case "check_health":
					if original.target != target || target.branch == "" || version == "" {
						continue
					}
					obs.kind, obs.sha, obs.merge = v.Outcome, version, original.key
					if obs.kind == "healthy" && out.Polls <= 0 {
						obs.kind = "unknown"
					}
					e.observations = append(e.observations, obs)
				}
			}
		}
	}
	return e, nil
}

func (a *App) ReleaseMetrics(ctx context.Context, cfg *config.Config, now int64) (map[string]ReleaseMetrics, error) {
	e, err := a.collectReleaseEvidence(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return e.aggregate(cfg, now), nil
}

func (e releaseEvidence) aggregate(cfg *config.Config, now int64) map[string]ReleaseMetrics {
	out := map[string]ReleaseMetrics{}
	type artifact struct {
		target releaseTarget
		sha    string
	}
	reverted := map[artifact]bool{}
	// Count only linked reverts of a known merge in the same deploy target.
	originals := map[artifact]bool{}
	for _, m := range e.merges {
		if m.target.branch != "" && m.sha != "" {
			originals[artifact{m.target, m.sha}] = true
		}
	}
	for _, m := range e.merges {
		p := out[m.key.project]
		p.Merged++
		original := artifact{m.target, strings.ToLower(m.reverts)}
		if m.sha != "" && m.sha != original.sha && originals[original] {
			p.Reverts++
			reverted[original] = true
		}
		out[m.key.project] = p
	}
	// At equal timestamps, retain visit order within a run. Conflicting
	// observations across runs in the same millisecond are not fresh proof.
	slices.SortStableFunc(e.observations, func(a, b releaseObservation) int {
		if a.at < b.at {
			return -1
		}
		if a.at > b.at {
			return 1
		}
		return 0
	})
	type state struct {
		sha       string
		healthy   bool
		at        int64
		runID     string
		ambiguous bool
	}
	live := map[releaseTarget]state{}
	verified := map[mergeKey]bool{}
	workflows, restored := map[rollbackKey]bool{}, map[rollbackKey]bool{}
	for _, obs := range e.observations {
		p := out[obs.target.project]
		st := live[obs.target]
		switch obs.kind {
		case "rollback":
			if workflows[obs.rollback] {
				continue
			}
			p.Rollbacks++
			workflows[obs.rollback] = true
			if sameReleaseSHA(st.sha, obs.sha) {
				st.healthy = false
			}
		case "live", "restored":
			if obs.kind == "restored" {
				st = state{}
			} else if !sameReleaseSHA(st.sha, obs.sha) {
				st = state{sha: obs.sha, ambiguous: st.at == obs.at && st.runID != obs.runID}
			}
			if workflows[obs.rollback] && !restored[obs.rollback] {
				p.Restorations++
				restored[obs.rollback] = true
			}
		case "healthy":
			if sameReleaseSHA(st.sha, obs.sha) {
				st.healthy = !st.ambiguous && !(st.at == obs.at && st.runID != obs.runID && !st.healthy)
			}
			m := e.merges[obs.merge]
			if m.reverts == "" && m.target == obs.target && sameReleaseSHA(m.sha, obs.sha) && !verified[obs.merge] {
				verified[obs.merge] = true
				p.Verified++
			}
		case "degraded", "timeout", "unknown":
			if sameReleaseSHA(st.sha, obs.sha) {
				st.healthy = false
			}
		}
		st.at, st.runID = obs.at, obs.runID
		live[obs.target] = st
		out[obs.target.project] = p
	}
	cutoff := now - (7 * 24 * time.Hour).Milliseconds()
	for k := range verified {
		m := e.merges[k]
		if m.at < cutoff || m.at > now || reverted[artifact{m.target, m.sha}] {
			continue
		}
		current := cfg.Projects[k.project]
		if current == nil || current.Spec.Deploy == nil || current.Spec.Deploy.Branch != m.target.branch || repoIdentity(cfg, current.Spec.Repo) != m.target.repo {
			continue
		}
		if st := live[m.target]; st.healthy && sameReleaseSHA(st.sha, m.sha) {
			p := out[k.project]
			p.Live7d++
			out[k.project] = p
		}
	}
	return out
}
