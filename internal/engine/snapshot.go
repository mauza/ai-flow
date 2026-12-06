package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

type executionSnapshot struct {
	Version  int               `json:"version"`
	Resolved *resolve.Resolved `json:"resolved"`
	Images   map[string]string `json:"images"`
	// Consumers outside the engine still read these catalog/environment settings.
	// Refuse drift rather than silently executing a different model/repo/skill.
	// Hashing also avoids copying URLs or MCP configuration into the database.
	Dependencies     string            `json:"dependencies"`
	PresetPrompts    map[string]string `json:"preset_prompts,omitempty"` // node ID to inherited preset prompt hash
	PromptAdmittedAt int64             `json:"prompt_admitted_at,omitempty"`
}

func snapshot(res *resolve.Resolved, cfg *config.Config, admittedAt int64) ([]byte, error) {
	images := map[string]string{}
	for _, n := range res.Nodes {
		images[n.Runtime] = cfg.Catalog.Runtimes[n.Runtime].Image
	}
	deps, err := executionDependencies(res, cfg, snapshotVersion)
	if err != nil {
		return nil, err
	}
	snap := executionSnapshot{Version: snapshotVersion, Resolved: res, Images: images, Dependencies: deps}
	if admittedAt > 0 {
		snap.PromptAdmittedAt = admittedAt
		snap.PresetPrompts = map[string]string{}
		for id, n := range res.Nodes {
			p, ok := cfg.Catalog.Presets[n.Preset]
			if !ok || p == nil || (n.Type != flow.TypeAgent && n.Type != flow.TypeLLM) || res.Flow.Spec.Nodes[id] == nil || res.Flow.Spec.Nodes[id].Prompt != "" || p.Prompt != n.Prompt {
				continue
			}
			hash := ""
			if text := strings.TrimSpace(p.Prompt); text != "" {
				sum := sha256.Sum256([]byte(text))
				hash = fmt.Sprintf("%x", sum[:5])
			}
			snap.PresetPrompts[id] = hash
		}
	}
	return json.Marshal(snap)
}

// snapshotVersion selects the dependency fingerprint. Version 1 also hashed
// each model's llm block (limits, fallbacks, on_limit), which Resolve already
// bakes into the pinned nodes: raising a model's token cap failed every active
// run with drift. Older snapshots keep their own version's fingerprint, so a
// rollout never fails runs that were already active.
const snapshotVersion = 2

// executionDependencies hashes the live settings a run depends on beyond its
// snapshot. Only what changes execution counts: descriptions, notes and other
// planner hints can be edited in Settings without failing active runs.
func executionDependencies(res *resolve.Resolved, cfg *config.Config, version int) (string, error) {
	deps := map[string]any{}
	addGrant := func(name string) {
		g := cfg.Catalog.Grants[name]
		if g == nil {
			deps["grant/"+name] = nil
			return
		}
		pinned := *g
		pinned.Description = ""
		deps["grant/"+name] = pinned
		if g.Kind == config.GrantMCP {
			// Headers and their secret values remain current authorization.
			deps["mcp/"+g.Server] = cfg.Env.MCP.Servers[g.Server].URL
		}
	}
	addGrant(res.Repo)
	for _, n := range res.Nodes {
		for _, g := range n.Grants {
			name, _, _ := strings.Cut(g, ":")
			addGrant(name)
		}
		for _, s := range n.Skills {
			if sk := cfg.Catalog.Skills[s]; sk != nil {
				deps["skill/"+s] = sk.Files
			} else {
				deps["skill/"+s] = nil
			}
		}
		if h := cfg.Catalog.Harnesses[n.Harness]; n.Type == flow.TypeAgent && (h.Instructions != "" || len(h.Settings) > 0) {
			// Only when set, so harnesses without either keep earlier hashes.
			deps["harness/"+n.Harness] = config.Harness{Instructions: h.Instructions, Settings: h.Settings}
		}
		if n.UsesPiFallback(cfg) {
			h := cfg.Catalog.Harnesses["pi"]
			if h.Instructions != "" || len(h.Settings) > 0 {
				deps["harness/pi"] = config.Harness{Instructions: h.Instructions, Settings: h.Settings}
			}
		}
		if n.LLM != nil {
			for _, name := range append([]string{n.LLM.Model}, n.LLM.Fallbacks...) {
				m := cfg.Catalog.Models[name]
				if m == nil {
					deps["model/"+name] = nil
					continue
				}
				deps["model/"+name] = pinnedModel(m, version)
				deps["upstream/"+m.Upstream] = cfg.Env.LLM.Upstreams[m.Upstream].BaseURL
			}
		}
	}
	runs := cfg.Env.Runs
	runs.MaxConcurrent = 0           // admission control is intentionally current
	runs.DefaultTimeout.Duration = 0 // already resolved per node
	// Added after version 1; leaving them out keeps version 1 hashes stable.
	runs.CPURequest, runs.MemoryRequest, runs.Affinity, runs.TmpSize = "", "", nil, ""
	if version >= 2 {
		// Where a pod runs and how big it is don't change what a step does.
		runs.CPU, runs.Memory, runs.NodeSelector, runs.ImagePullPolicy, runs.JobTTL, runs.CachePVC = "", "", nil, "", flow.Duration{}, ""
	}
	deps["runs"] = runs
	deps["git_author"] = []string{cfg.Env.Git.AuthorName, cfg.Env.Git.AuthorEmail}
	deps["github_api"] = cfg.Env.GitHub.APIURL
	data, err := json.Marshal(deps)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// pinnedModel keeps the model fields that change what a run executes: the
// upstream and model id, what the runner tells the harness (context size,
// reasoning, thinking format, reply cap), and the model's own llm defaults.
// Planner hints (size, tool use, cost label, notes), prices (accounting) and
// max_concurrency (admission control) may change while runs are active.
func pinnedModel(m *config.Model, version int) config.Model {
	p := config.Model{Upstream: m.Upstream, Model: m.Model, ContextTokens: m.ContextTokens, Reasoning: m.Reasoning,
		ThinkingFormat: m.ThinkingFormat, MaxOutputTokens: m.MaxOutputTokens}
	if version == 1 {
		p.LLM = m.LLM
	}
	return p
}

// DriftedRuns lists the queued, running and waiting runs that cfg would fail
// with configuration drift.
func (e *Engine) DriftedRuns(ctx context.Context, cfg *config.Config) ([]string, error) {
	runs, err := e.store.ListRuns(ctx, store.RunFilter{Statuses: []string{store.RunQueued, store.RunRunning, store.RunWaiting}, Limit: -1})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range runs {
		snap, err := e.loadSnapshot(ctx, r)
		if err != nil {
			continue // fails on its own; not caused by this change
		}
		deps, err := executionDependencies(snap.Resolved, cfg, snap.Version)
		if err != nil {
			return nil, err
		}
		if deps != snap.Dependencies {
			out = append(out, r.ID)
		}
	}
	return out, nil
}

func (e *Engine) loadSnapshot(ctx context.Context, r *store.Run) (*executionSnapshot, error) {
	data := r.Snapshot
	if len(data) == 0 {
		// Legacy runs cannot recover historical settings. Pin the first observed
		// configuration once, durably, and record that adoption for operators.
		fresh, err := e.store.GetRun(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		data = fresh.Snapshot
		if len(data) == 0 {
			fv, err := e.store.GetFlow(ctx, r.FlowName, r.FlowVersion)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil, rejectf("saved flow %s v%d is missing", r.FlowName, r.FlowVersion)
				}
				return nil, err
			}
			cfg := e.cfg.Current()
			res, err := resolveVersion(fv, cfg)
			if err != nil {
				return nil, err
			}
			// The branch base was already pinned on the run even in version 0.
			res.Base = r.Base
			data, err = snapshot(res, cfg, 0)
			if err != nil {
				return nil, err
			}
			if err := e.store.PinSnapshot(ctx, r.ID, data); err != nil {
				return nil, err
			}
			fresh, err = e.store.GetRun(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			data = fresh.Snapshot
			e.event(ctx, r, "", "snapshot_adopted", "Legacy run execution settings pinned from current configuration")
		}
	}
	return decodeSnapshot(data)
}

func decodeSnapshot(data []byte) (*executionSnapshot, error) {
	var snap executionSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, rejectf("execution snapshot: %v", err)
	}
	if snap.Version < 1 || snap.Version > snapshotVersion || snap.Resolved == nil || snap.Resolved.Flow == nil || len(snap.Resolved.Nodes) == 0 {
		return nil, rejectf("unsupported or invalid execution snapshot version %d", snap.Version)
	}
	return &snap, nil
}

// Resolved preserves the broker-facing API. Defaults/presets/budgets are pinned;
// authorization is always checked against the current project and catalog.
func (e *Engine) Resolved(ctx context.Context, r *store.Run) (*resolve.Resolved, error) {
	snap, err := e.loadSnapshot(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := snap.validate(e.cfg.Current(), r.ID); err != nil {
		return nil, err
	}
	return snap.Resolved, nil
}

func (snap *executionSnapshot) validate(cfg *config.Config, runID string) error {
	current := *snap.Resolved
	current.Project = cfg.Projects[current.Flow.Metadata.Project]
	if issues := resolve.Validate(&current, cfg); resolve.HasErrors(issues) {
		return rejectf("pinned execution is not currently authorized/valid: %v", issues)
	}
	deps, err := executionDependencies(snap.Resolved, cfg, snap.Version)
	if err != nil {
		return err
	}
	if deps != snap.Dependencies {
		return rejectf("execution configuration drift for run %s; create a new run with the intended settings", runID)
	}
	return nil
}

// PinnedResolved returns the resolved flow pinned in r's snapshot without
// checking current live config drift. This lets retrospectives, graders, and
// prompt-version tracking inspect historical runs even after presets or
// settings have been edited.
func (e *Engine) PinnedResolved(ctx context.Context, r *store.Run) (*resolve.Resolved, error) {
	return PinnedResolved(ctx, &e.store.Reader, e.cfg.Current(), r)
}

// PinnedResolved uses the supplied reader and config to resolve legacy runs.
func PinnedResolved(ctx context.Context, reader *store.Reader, cfg *config.Config, r *store.Run) (*resolve.Resolved, error) {
	if len(r.Snapshot) > 0 {
		var snap executionSnapshot
		if err := json.Unmarshal(r.Snapshot, &snap); err == nil && snap.Resolved != nil && len(snap.Resolved.Nodes) > 0 {
			return snap.Resolved, nil
		}
	}
	fv, err := reader.GetFlow(ctx, r.FlowName, r.FlowVersion)
	if err != nil {
		return nil, err
	}
	f, err := flow.Parse([]byte(fv.YAML))
	if err != nil {
		return nil, err
	}
	return resolve.Resolve(f, cfg), nil
}

// PresetPromptExposures returns only inherited prompts exchanged with a runner
// from a snapshot taken at admission, never from a legacy snapshot adoption.
func PresetPromptExposures(r *store.Run, visits []*store.Visit) map[string]store.PromptExposure {
	var snap executionSnapshot
	out := map[string]store.PromptExposure{}
	if json.Unmarshal(r.Snapshot, &snap) != nil || snap.Resolved == nil || snap.PromptAdmittedAt <= 0 || r.Resumes != 0 {
		return out
	}
	for _, v := range visits {
		// The broker sets StartedAt at exchange, not at visit creation or job submission.
		if v.StartedAt == 0 {
			continue
		}
		if hash, ok := snap.PresetPrompts[v.Node]; ok {
			if n := snap.Resolved.Nodes[v.Node]; n != nil {
				out["preset:"+n.Preset] = store.PromptExposure{VersionHash: hash, AdmittedAt: snap.PromptAdmittedAt}
			}
		}
	}
	return out
}
