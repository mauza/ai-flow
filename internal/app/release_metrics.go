package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/store"
)

type ReleaseMetrics struct {
	Merged, Rollbacks, Restorations, Reverts, Verified, Live7d int64
}

type releaseTarget struct{ Project, Repo, Branch string }
type mergeKey struct {
	Project, Repo string
	Number        int
}
type rollbackKey struct {
	Project, Repo string
	Id            int64
}
type releaseMerge struct {
	Key                  mergeKey
	Target               releaseTarget
	SHA, Parent, Reverts string
	At                   int64
	Authoritative        bool
}

type releaseObservation struct {
	Target    releaseTarget
	Kind, SHA string
	Merge     mergeKey
	Rollback  rollbackKey
	At        int64
	RunID     string
}

type releaseEvidence struct {
	merges       map[mergeKey]releaseMerge
	observations []releaseObservation
}

type releaseOutput struct {
	Number                                        int
	SHA, Repository, Base, Version, Previous, URL string
	MergedAt                                      int64  `json:"merged_at"`
	ParentSHA                                     string `json:"previous_sha"`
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

func (a *App) collectReleaseEvidence(ctx context.Context, reader *store.Reader, cfg *config.Config) (releaseEvidence, error) {
	e := releaseEvidence{merges: map[mergeKey]releaseMerge{}}
	if a.Engine == nil {
		return e, nil
	}
	archived, err := reader.ListKV(ctx, store.ReleaseMetricArchivePrefix)
	if err != nil {
		return e, err
	}
	for _, key := range slices.Sorted(maps.Keys(archived)) {
		var archive releaseArchive
		if err := json.Unmarshal([]byte(archived[key]), &archive); err != nil {
			return e, err
		}
		for _, m := range archive.Merges {
			e.addMerge(m)
		}
		e.observations = append(e.observations, archive.Observations...)
	}
	// No UI pagination cap. The scan only reads local evidence, never providers.
	for project := range cfg.Projects {
		runs, err := reader.ListRuns(ctx, store.RunFilter{Project: project, Limit: -1})
		if err != nil {
			return e, err
		}
		if err := e.collectRuns(ctx, reader, cfg, runs); err != nil {
			return e, err
		}
	}
	return e, nil
}

type releaseArchive struct {
	Merges       []releaseMerge
	Observations []releaseObservation
}

// DeleteFlow retains only normalized metrics evidence, not the deleted run or visit payloads.
func (a *App) DeleteFlow(ctx context.Context, name string) (*store.DeletedFlow, error) {
	cfg := a.Cfg.Current()
	return a.Engine.DeleteFlow(ctx, name, func(reader *store.Reader) ([]byte, error) {
		runs, err := reader.ListRuns(ctx, store.RunFilter{FlowName: name, Limit: -1})
		if err != nil {
			return nil, err
		}
		e := releaseEvidence{merges: map[mergeKey]releaseMerge{}}
		if err := e.collectRuns(ctx, reader, cfg, runs); err != nil {
			return nil, err
		}
		if len(e.merges) == 0 && len(e.observations) == 0 {
			return nil, nil
		}
		return json.Marshal(releaseArchive{slices.Collect(maps.Values(e.merges)), e.observations})
	})
}

func (e releaseEvidence) addMerge(m releaseMerge) {
	old, ok := e.merges[m.Key]
	if m.Reverts == "" {
		m.Reverts = old.Reverts
	}
	if m.SHA == "" {
		m.SHA = old.SHA
	}
	if m.Target == old.Target && m.SHA == old.SHA {
		if m.Parent == "" {
			m.Parent = old.Parent
		} else if old.Parent == "" {
			old.Parent = m.Parent
		}
	}
	if !ok || (m.Authoritative && !old.Authoritative) || (m.Authoritative == old.Authoritative && m.At < old.At) {
		e.merges[m.Key] = m
	} else {
		if old.Reverts == "" {
			old.Reverts = m.Reverts
		}
		if old.SHA == "" {
			old.SHA = m.SHA
		}
		e.merges[m.Key] = old
	}
}

func (e *releaseEvidence) collectRuns(ctx context.Context, reader *store.Reader, cfg *config.Config, runs []*store.Run) error {
	for _, r := range runs {
		vs, err := reader.Visits(ctx, r.ID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(vs, func(v *store.Visit) bool {
			return v.Type == flow.TypeAction && v.Status == store.VisitSucceeded && v.FinishedAt != 0
		}) {
			continue
		}
		res, err := engine.PinnedResolved(ctx, reader, cfg, r)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		repo := repoIdentity(cfg, res.Repo)
		var branch string
		if res.Project != nil && res.Project.Spec.Deploy != nil {
			branch = res.Project.Spec.Deploy.Branch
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
			if engine.PreparedRevert(res, v, original.SHA) {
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
			target := releaseTarget{r.Project, out.Repository, branch}
			obs := releaseObservation{Target: target, At: v.FinishedAt, RunID: r.ID}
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
					target.Branch = ""
				}
				key := mergeKey{r.Project, out.Repository, out.Number}
				m := releaseMerge{Key: key, Target: target, SHA: strings.ToLower(out.SHA), Parent: strings.ToLower(out.ParentSHA), Reverts: out.RevertsSHA, At: out.MergedAt, Authoritative: out.MergedAt > 0}
				if !m.Authoritative {
					m.At = v.FinishedAt
				}
				// Legacy runs have a prepared commit + a recorded opening of this PR
				// after that preset. New action records use the confirmed PR head.
				if legacyIdentity && !m.Authoritative && out.RevertsSHA == "" && prepared != "" && revertPR == out.Number &&
					original.Target == target && target.Branch != "" && original.Key != key {
					m.Reverts = original.SHA
				}
				e.addMerge(m)
				original = m
				prepared, version, previous, revertPR, rollback = "", "", "", 0, rollbackKey{}
			case "rollback_deploy":
				if v.Outcome != "rolled_back" || out.Repository == "" {
					continue
				}
				id := out.WorkflowID
				if id == 0 {
					raw, err := reader.GetKV(ctx, fmt.Sprintf("dispatch/%s/%d", r.ID, v.Seq))
					if err != nil && !errors.Is(err, store.ErrNotFound) {
						return err
					}
					_, raw, _ = strings.Cut(raw, ":")
					id, _ = strconv.ParseInt(raw, 10, 64)
				}
				if id <= 0 {
					continue
				}
				rollback = rollbackKey{r.Project, out.Repository, id}
				previous = out.Previous
				obs.Kind, obs.Rollback, obs.SHA = "rollback", rollback, out.SHA
				if obs.SHA == "" {
					obs.SHA = original.SHA
				}
				e.observations = append(e.observations, obs)
			case "wait_for_deploy":
				if target.Branch == "" || target.Repo == "" {
					continue
				}
				if v.Outcome == "deployed" && out.RestoredBaseline {
					// Probes may restore different versions; the last probe's
					// version is not evidence of a single live artifact.
					obs.Kind, obs.Rollback = "restored", rollback
					e.observations = append(e.observations, obs)
					version = ""
					continue
				}
				if v.Outcome != "deployed" || out.Version == "" || (out.ExpectedSHA != "" && !sameReleaseSHA(out.ExpectedSHA, out.Version)) {
					obs.Kind, obs.SHA = "unknown", original.SHA
					if out.ExpectedSHA != "" {
						obs.SHA = out.ExpectedSHA
					}
					e.observations = append(e.observations, obs)
					version = ""
					continue
				}
				version = out.Version
				obs.Kind, obs.SHA = "live", version
				if previous != "" && sameReleaseSHA(previous, version) {
					obs.Rollback = rollback
				}
				e.observations = append(e.observations, obs)
			case "check_health":
				if original.Target != target || target.Branch == "" || version == "" {
					continue
				}
				obs.Kind, obs.SHA, obs.Merge = v.Outcome, version, original.Key
				if obs.Kind == "healthy" && out.Polls <= 0 {
					obs.Kind = "unknown"
				}
				e.observations = append(e.observations, obs)
			}
		}
	}
	return nil
}

func (e releaseEvidence) aggregate(cfg *config.Config, now int64) map[string]ReleaseMetrics {
	out := map[string]ReleaseMetrics{}
	type artifact struct {
		target releaseTarget
		sha    string
	}
	reverted := map[artifact]bool{}
	// Index known deploy merges and their recorded first-parent edges by target.
	parents := map[artifact]string{}
	conflictingParents := map[artifact]bool{}
	for _, m := range e.merges {
		if m.Target.Branch == "" || m.SHA == "" {
			continue
		}
		k := artifact{m.Target, m.SHA}
		if parent := parents[k]; parent != "" {
			if m.Parent != "" && m.Parent != parent {
				conflictingParents[k] = true
			}
		} else {
			parents[k] = m.Parent
		}
	}
	for _, m := range e.merges {
		p := out[m.Key.Project]
		p.Merged++
		original := artifact{m.Target, strings.ToLower(m.Reverts)}
		if _, known := parents[original]; known && m.SHA != "" && m.SHA != original.sha {
			p.Reverts++
			reverted[original] = true
		}
		out[m.Key.Project] = p
	}
	// At equal timestamps, retain visit order within a run. Conflicting
	// observations across runs in the same millisecond are not fresh proof.
	slices.SortStableFunc(e.observations, func(a, b releaseObservation) int {
		if a.At < b.At {
			return -1
		}
		if a.At > b.At {
			return 1
		}
		// Moving observations to the archive must not reorder tied runs.
		return strings.Compare(a.RunID, b.RunID)
	})
	type state struct {
		SHA       string
		healthy   bool
		At        int64
		RunID     string
		ambiguous bool
	}
	live := map[releaseTarget]state{}
	verified := map[mergeKey]bool{}
	workflows, restored := map[rollbackKey]bool{}, map[rollbackKey]bool{}
	for _, obs := range e.observations {
		p := out[obs.Target.Project]
		st := live[obs.Target]
		switch obs.Kind {
		case "rollback":
			if workflows[obs.Rollback] {
				continue
			}
			p.Rollbacks++
			workflows[obs.Rollback] = true
			if sameReleaseSHA(st.SHA, obs.SHA) {
				st.healthy = false
			}
		case "live", "restored":
			if obs.Kind == "restored" {
				st = state{}
			} else if !sameReleaseSHA(st.SHA, obs.SHA) {
				st = state{SHA: obs.SHA, ambiguous: st.At == obs.At && st.RunID != obs.RunID}
			}
			if workflows[obs.Rollback] && !restored[obs.Rollback] {
				p.Restorations++
				restored[obs.Rollback] = true
			}
		case "healthy":
			if sameReleaseSHA(st.SHA, obs.SHA) {
				st.healthy = !st.ambiguous && !(st.At == obs.At && st.RunID != obs.RunID && !st.healthy)
			}
			m := e.merges[obs.Merge]
			if m.Reverts == "" && m.Target == obs.Target && sameReleaseSHA(m.SHA, obs.SHA) && !verified[obs.Merge] {
				verified[obs.Merge] = true
				p.Verified++
			}
		case "degraded", "timeout", "unknown":
			if sameReleaseSHA(st.SHA, obs.SHA) {
				st.healthy = false
			}
		}
		st.At, st.RunID = obs.At, obs.RunID
		live[obs.Target] = st
		out[obs.Target.Project] = p
	}
	// Resolve version abbreviations only when they identify one recorded merge.
	// From that healthy artifact, walk exact recorded edges, stopping at gaps.
	heads := map[releaseTarget]string{}
	ambiguousHeads := map[releaseTarget]bool{}
	for k := range parents {
		if st := live[k.target]; st.healthy && sameReleaseSHA(st.SHA, k.sha) {
			ambiguousHeads[k.target] = heads[k.target] != ""
			heads[k.target] = k.sha
		}
	}
	stillLive := map[artifact]bool{}
	for target, sha := range heads {
		if ambiguousHeads[target] {
			continue
		}
		for k := (artifact{target, sha}); k.sha != "" && !stillLive[k]; k.sha = parents[k] {
			stillLive[k] = true
			if conflictingParents[k] {
				break
			}
		}
	}
	cutoff := now - (7 * 24 * time.Hour).Milliseconds()
	for k := range verified {
		m := e.merges[k]
		if m.At < cutoff || m.At > now || reverted[artifact{m.Target, m.SHA}] {
			continue
		}
		current := cfg.Projects[k.Project]
		if current == nil || current.Spec.Deploy == nil || current.Spec.Deploy.Branch != m.Target.Branch || repoIdentity(cfg, current.Spec.Repo) != m.Target.Repo {
			continue
		}
		if stillLive[artifact{m.Target, m.SHA}] {
			p := out[k.Project]
			p.Live7d++
			out[k.Project] = p
		}
	}
	return out
}
