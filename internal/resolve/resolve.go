// Package resolve turns a flow document into effective per-node settings
// (presets and defaults applied) and validates it against the catalog and
// project. The same code backs the planner, the UI, the CLI and the runtime.
package resolve

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
)

// Resolved is a flow with every node's effective settings.
type Resolved struct {
	Flow    *flow.Flow
	Project *config.Project
	Repo    string // git grant name
	Base    string
	Nodes   map[string]*Node
	Order   []string

	templateIssues []Issue // found while expanding; not part of a run's snapshot
}

// Node is the effective configuration of one node.
type Node struct {
	ID     string
	Preset string
	flow.Node
}

// UsesPiFallback reports whether an Antigravity agent can hand off to Pi.
func (n *Node) UsesPiFallback(cfg *config.Config) bool {
	if n.Type != flow.TypeAgent || n.Harness != "antigravity" || n.LLM == nil {
		return false
	}
	for _, name := range n.LLM.Fallbacks {
		if m := cfg.Catalog.Models[name]; m != nil && !cfg.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
			return true
		}
	}
	return false
}

// Resolve applies templates, presets and defaults. It never fails; problems surface in Validate.
func Resolve(f *flow.Flow, cfg *config.Config) *Resolved {
	f, templateIssues := expandTemplates(f, cfg)
	var proj *config.Project
	if f.Metadata.Project != "" {
		proj = cfg.Projects[f.Metadata.Project]
	}
	r := &Resolved{Flow: f, Project: proj, Nodes: map[string]*Node{}, templateIssues: templateIssues}
	if f.Spec.Repo != nil {
		r.Repo, r.Base = f.Spec.Repo.Grant, f.Spec.Repo.Base
	}
	if proj != nil {
		if r.Repo == "" {
			r.Repo = proj.Spec.Repo
		}
		if r.Base == "" {
			r.Base = proj.Spec.Base
		}
	}
	if r.Base == "" {
		r.Base = "main"
	}

	for id, raw := range f.Spec.Nodes {
		n := &Node{ID: id}
		n.Node = *cloneNode(raw)
		if raw.Uses != "" {
			name := strings.TrimPrefix(raw.Uses, "preset/")
			n.Preset = name
			if p, ok := cfg.Catalog.Presets[name]; ok {
				fill(&n.Node, &p.Node)
				if raw.Outcomes == nil && len(p.OptionalOutcomes) > 0 {
					n.Outcomes = slices.DeleteFunc(slices.Clone(n.Outcomes), func(o string) bool {
						_, routed := raw.Next[o]
						return !routed && slices.Contains(p.OptionalOutcomes, o)
					})
				}
			}
		}
		fillDefaults(&n.Node, f.Spec.Defaults)
		if proj != nil {
			fillDefaults(&n.Node, proj.Spec.Defaults)
		}
		// A model's own llm settings (e.g. a larger token budget for a free
		// local model) are more specific than the catalog-wide defaults.
		if n.Type == flow.TypeLLM || n.Type == flow.TypeAgent {
			name := n.Model
			if n.LLM != nil && n.LLM.Model != "" {
				name = n.LLM.Model
			}
			if m := cfg.Catalog.Models[name]; m != nil {
				if m.LLM != nil {
					fillDefaults(&n.Node, &flow.Node{LLM: m.LLM})
				}
				// Models on an antigravity upstream use the antigravity harness
				// by default, before catalog.defaults fills in pi.
				if n.Type == flow.TypeAgent && n.Harness == "" && cfg.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
					n.Harness = "antigravity"
				}
			}
		}
		fillDefaults(&n.Node, cfg.Catalog.Defaults)
		if n.Harness == "" && n.Type == flow.TypeAgent {
			n.Harness = "pi"
		}
		if n.Timeout.Duration == 0 && flow.PodType(n.Type) {
			n.Timeout.Duration = cfg.Env.Runs.DefaultTimeout.Duration
		}
		if spec, ok := flow.Actions[n.Action]; ok && n.Type == flow.TypeAction && spec.Waits && n.Timeout.Duration == 0 {
			n.Timeout.Duration = spec.Timeout
		}
		if n.OnExhausted == "" && n.MaxVisits > 0 {
			n.OnExhausted = flow.Fail
		}
		if n.Type == flow.TypeLLM || n.Type == flow.TypeAgent {
			n.LLM = effectiveLLM(&n.Node, cfg)
			n.Model = n.LLM.Model
		}
		switch n.Type {
		case flow.TypeParallel:
			// The parallel node continues at its join once every branch is there.
			n.Next = map[string]string{flow.OutcomeJoined: n.Join}
		case flow.TypeJoin:
			if n.Default == "" && len(n.Cases) == 0 {
				n.Default = "done"
			}
		}
		n.Outcomes = effectiveOutcomes(&n.Node)
		r.Nodes[id] = n
	}
	if proj != nil && proj.Spec.Review != nil && proj.Spec.Review.Rounds > 0 {
		// The project's review budget: only nodes that actually participate in
		// a cycle get raised to review.rounds. Non-cycle nodes (e.g. initial
		// investigation, failure reports) keep their own max_visits so they
		// cannot loop needlessly. Actions and gates keep their own limits too.
		cycling := nodesInCycles(r)
		for id, n := range r.Nodes {
			if cycling[id] && n.MaxVisits > 0 && n.MaxVisits < proj.Spec.Review.Rounds &&
				(n.Type == flow.TypeAgent || n.Type == flow.TypeLLM || n.Type == flow.TypeCheck) {
				n.MaxVisits = proj.Spec.Review.Rounds
			}
		}
	}
	r.Order = f.NodeIDs()
	return r
}

// nodesInCycles returns every node ID that lies on at least one directed cycle
// in the resolved flow graph (following transitions and parallel branch/join edges).
func nodesInCycles(r *Resolved) map[string]bool {
	out := map[string]bool{}
	for start := range r.Nodes {
		seen := map[string]bool{}
		queue := append([]string{}, r.Nodes[start].Targets()...)
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			if cur == start {
				out[start] = true
				break
			}
			if seen[cur] || flow.Terminal(cur) {
				continue
			}
			seen[cur] = true
			if n := r.Nodes[cur]; n != nil {
				queue = append(queue, n.Targets()...)
			}
		}
	}
	return out
}

func cloneNode(n *flow.Node) *flow.Node {
	if n == nil {
		return &flow.Node{}
	}
	c := *n
	if n.LLM != nil {
		l := *n.LLM
		if l.Limits != nil {
			l.Limits = cloneLimits(l.Limits)
		}
		c.LLM = &l
	}
	return &c
}

// fillDefaults applies the execution settings of a defaults block. Defaults only
// shape how pod nodes run; they never add prompts, outcomes or transitions, and
// a default timeout must not turn into a gate timeout.
func fillDefaults(dst, src *flow.Node) {
	if src == nil || !flow.PodType(dst.Type) {
		return
	}
	d := &flow.Node{Model: src.Model, Runtime: src.Runtime, Timeout: src.Timeout, Retry: src.Retry, LLM: src.LLM}
	if dst.Type == flow.TypeAgent {
		d.Harness = src.Harness
	}
	fill(dst, d)
}

// fill copies src fields into dst where dst has the zero value.
func fill(dst, src *flow.Node) {
	if src == nil {
		return
	}
	str := func(d *string, s string) {
		if *d == "" {
			*d = s
		}
	}
	str(&dst.Type, src.Type)
	str(&dst.Description, src.Description)
	str(&dst.Model, src.Model)
	str(&dst.Harness, src.Harness)
	str(&dst.Runtime, src.Runtime)
	str(&dst.Prompt, src.Prompt)
	str(&dst.OnExhausted, src.OnExhausted)
	str(&dst.Run, src.Run)
	str(&dst.Default, src.Default)
	str(&dst.Action, src.Action)
	if dst.Grants == nil {
		dst.Grants = src.Grants
	}
	if dst.Skills == nil {
		dst.Skills = src.Skills
	}
	if dst.Inputs == nil {
		dst.Inputs = src.Inputs
	}
	if dst.Outputs == nil {
		dst.Outputs = src.Outputs
	}
	if dst.Outcomes == nil {
		dst.Outcomes = src.Outcomes
	}
	if dst.Next == nil {
		dst.Next = src.Next
	}
	if dst.ExitCodes == nil {
		dst.ExitCodes = src.ExitCodes
	}
	if dst.Cases == nil {
		dst.Cases = src.Cases
	}
	if dst.With == nil {
		dst.With = src.With
	}
	if dst.MaxVisits == 0 {
		dst.MaxVisits = src.MaxVisits
	}
	if dst.Timeout.Duration == 0 {
		dst.Timeout = src.Timeout
	}
	if dst.Retry == nil {
		dst.Retry = src.Retry
	}
	if src.LLM != nil {
		if dst.LLM == nil {
			// Deep copy: later layers merge into Limits and OnLimit, which must
			// never write through to a preset, model or defaults block.
			dst.LLM = cloneLLM(src.LLM)
		} else {
			fillLLM(dst.LLM, src.LLM)
		}
	}
}

func fillLLM(dst, src *flow.LLMConfig) {
	if src == nil {
		return
	}
	if dst.Model == "" {
		dst.Model = src.Model
	}
	if dst.Fallbacks == nil {
		dst.Fallbacks = src.Fallbacks
	}
	if dst.Thinking == "" {
		dst.Thinking = src.Thinking
	}
	if dst.Limits == nil && src.Limits != nil {
		dst.Limits = cloneLimits(src.Limits)
	} else if dst.Limits != nil && src.Limits != nil {
		// Limits merge per field: raising tokens keeps the default turn cap.
		if dst.Limits.Tokens == 0 {
			dst.Limits.Tokens = src.Limits.Tokens
		}
		if dst.Limits.USD == 0 {
			dst.Limits.USD = src.Limits.USD
		}
		if dst.Limits.Turns == 0 {
			dst.Limits.Turns = src.Limits.Turns
		}
		if dst.Limits.ModelCalls == nil && src.Limits.ModelCalls != nil {
			dst.Limits.ModelCalls = new(*src.Limits.ModelCalls)
		}
		if dst.Limits.InputTokens == nil && src.Limits.InputTokens != nil {
			dst.Limits.InputTokens = new(*src.Limits.InputTokens)
		}
	}
	if len(src.OnLimit) > 0 {
		if dst.OnLimit == nil {
			dst.OnLimit = map[string]*flow.OnLimit{}
		}
		for k, v := range src.OnLimit {
			if _, ok := dst.OnLimit[k]; !ok {
				dst.OnLimit[k] = v
			}
		}
	}
}

// DefaultOnLimit applies when neither node, preset, defaults nor model say otherwise.
var DefaultOnLimit = map[string]*flow.OnLimit{
	flow.LimitRateLimited:     {Action: flow.ActRetry, Max: 5, Backoff: flow.Duration{Duration: 20 * time.Second}, Then: flow.ActFail},
	flow.LimitQuotaExhausted:  {Action: flow.ActWait, MaxWait: flow.Duration{Duration: 30 * time.Minute}, Then: flow.ActFail},
	flow.LimitContextExceeded: {Action: flow.ActFail},
	flow.LimitBudgetExceeded:  {Action: flow.ActFail},
}

func effectiveLLM(n *flow.Node, cfg *config.Config) *flow.LLMConfig {
	l := &flow.LLMConfig{}
	if n.LLM != nil {
		*l = *n.LLM
		if n.LLM.OnLimit != nil {
			l.OnLimit = map[string]*flow.OnLimit{}
			for k, v := range n.LLM.OnLimit {
				l.OnLimit[k] = v
			}
		}
	}
	if l.Model == "" {
		l.Model = n.Model
	}
	if m, ok := cfg.Catalog.Models[l.Model]; ok {
		fillLLM(l, m.LLM)
	}
	fillLLM(l, &flow.LLMConfig{OnLimit: DefaultOnLimit})
	return l
}

func effectiveOutcomes(n *flow.Node) []string {
	var out []string
	add := func(o string) {
		if o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	for _, o := range n.Outcomes {
		add(o)
	}
	switch n.Type {
	case flow.TypeCheck:
		if len(n.Outcomes) == 0 {
			if len(n.ExitCodes) == 0 {
				add("pass")
				add("fail")
			}
			keys := make([]string, 0, len(n.ExitCodes))
			for k := range n.ExitCodes {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				add(n.ExitCodes[k])
			}
		}
	case flow.TypeSwitch, flow.TypeJoin:
		if len(n.Outcomes) == 0 {
			for _, c := range n.Cases {
				add(c.Outcome)
			}
			add(n.Default)
		}
	case flow.TypeParallel:
		return []string{flow.OutcomeJoined}
	case flow.TypeAction:
		if spec, ok := flow.Actions[n.Action]; ok && len(out) == 0 {
			for _, o := range spec.Outcomes {
				add(o)
			}
			if spec.Waits {
				add(flow.OutcomeTimeout)
			}
		} else if len(out) == 0 {
			add("done")
		}
	case flow.TypeGate:
		if n.Timeout.Duration > 0 {
			add(flow.OutcomeTimeout)
		}
	case flow.TypeLLM, flow.TypeAgent:
		if n.LLM != nil {
			for _, ol := range n.LLM.OnLimit {
				if ol != nil && (ol.Action == flow.ActOutcome || ol.Then == flow.ActOutcome) {
					add(flow.OutcomeLimit)
				}
			}
		}
	}
	return out
}

// CheckExitCodes returns exit code → outcome with defaults filled in.
func CheckExitCodes(n *flow.Node) map[string]string {
	if len(n.ExitCodes) > 0 {
		return n.ExitCodes
	}
	return map[string]string{"0": "pass", "default": "fail"}
}

// Targets returns every transition target of n, including on_exhausted.
func (n *Node) Targets() []string {
	t := append([]string{}, n.Branches...)
	for _, o := range n.Outcomes {
		if v, ok := n.Next[o]; ok {
			t = append(t, v)
		}
	}
	if n.MaxVisits > 0 && n.OnExhausted != "" {
		t = append(t, n.OnExhausted)
	}
	return t
}

func cloneLLM(src *flow.LLMConfig) *flow.LLMConfig {
	l := *src
	l.Fallbacks = append([]string(nil), src.Fallbacks...)
	if src.Limits != nil {
		l.Limits = cloneLimits(src.Limits)
	}
	if src.OnLimit != nil {
		l.OnLimit = map[string]*flow.OnLimit{}
		for k, v := range src.OnLimit {
			l.OnLimit[k] = v
		}
	}
	return &l
}

func cloneLimits(src *flow.Limits) *flow.Limits {
	l := *src
	if src.ModelCalls != nil {
		l.ModelCalls = new(*src.ModelCalls)
	}
	if src.InputTokens != nil {
		l.InputTokens = new(*src.InputTokens)
	}
	return &l
}
