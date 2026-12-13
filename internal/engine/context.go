package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/northstar"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/tmpl"
)

// TemplateContext is what ${{ }} references and switch CEL expressions see:
// task, run, nodes (latest visit of each node) and the node's own inputs.
func (e *Engine) TemplateContext(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node) map[string]any {
	return e.templateContext(ctx, r, res, n)
}

func (e *Engine) templateContext(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node) map[string]any {
	c, err := e.checkedTemplateContext(ctx, r, res, n)
	if err != nil {
		slog.Error("template context", "run", r.ID, "err", err)
	}
	return c
}

func (e *Engine) checkedTemplateContext(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node) (map[string]any, error) {
	task := map[string]any{"title": res.Flow.Metadata.Name, "body": res.Flow.Spec.Description}
	t, err := e.optionalTask(ctx, r)
	if err != nil {
		return nil, err
	}
	if t != nil {
		task = map[string]any{"id": t.ID, "title": t.Title, "body": t.Body, "url": t.URL, "identifier": t.Identifier}
	}
	var diff map[string]any
	json.Unmarshal(r.Diff, &diff)
	if diff == nil {
		diff = map[string]any{}
	}
	for _, k := range []string{"files_changed", "lines_added", "lines_removed", "lines_changed"} {
		if _, ok := diff[k]; !ok {
			diff[k] = 0.0
		}
	}
	runCtx := map[string]any{"id": r.ID, "branch": r.Branch, "base": r.Base, "diff": diff, "pr_url": r.PRURL, "resumes": r.Resumes, "resume_note": r.ResumeNote, "steer_note": r.SteerNote, "extra_visits": r.ExtraVisits}
	nodes := map[string]any{}
	visits, err := e.store.Visits(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	var lastDone *store.Visit
	history := map[string][]any{}
	for _, v := range visits {
		if v.Status != store.VisitSucceeded {
			continue
		}
		var outputs map[string]any
		json.Unmarshal(v.Outputs, &outputs)
		history[v.Node] = append(history[v.Node], map[string]any{"visit": v.Visit, "outcome": v.Outcome, "summary": v.Summary, "outputs": outputs})
		if node := res.Nodes[v.Node]; node != nil && node.Action == "merge_pull_request" && v.Outcome == "merged" {
			// run.merged_sha: the latest merge, whatever the deploy node is called.
			if sha, _ := outputs["sha"].(string); sha != "" {
				runCtx["merged_sha"] = sha
			}
			// run.previous_sha: the first parent of that merge.
			if prev, _ := outputs["previous_sha"].(string); prev != "" {
				runCtx["previous_sha"] = prev
			}
		}
		nodes[v.Node] = map[string]any{"outcome": v.Outcome, "summary": v.Summary, "outputs": outputs, "visit": v.Visit}
		lastDone = v
	}
	// history: every successful visit of the node, oldest first. Loops use it
	// to see earlier passes (e.g. all review comments, not just the latest).
	for id, h := range history {
		nodes[id].(map[string]any)["history"] = h
	}
	if lastDone != nil {
		runCtx["last_node"] = lastDone.Node
		runCtx["last_outcome"] = lastDone.Outcome
	}
	c := map[string]any{"task": task, "run": runCtx, "nodes": nodes}
	inputs := map[string]any{}
	if n != nil {
		for k, s := range n.Inputs {
			v, _ := RenderText(s, c)
			inputs[k] = v
		}
	}
	c["inputs"] = inputs
	return c, nil
}

// RenderText renders ${{ }} references.
func RenderText(s string, c map[string]any) (string, []string) {
	return tmpl.Render(s, c)
}

// ContextMarkdown is the context section a pod node gets: the task, the flow
// so far, and the step that routed here.
func (e *Engine) ContextMarkdown(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node, seq int) string {
	var sb strings.Builder
	title, body, ident := res.Flow.Metadata.Name, res.Flow.Spec.Description, ""
	if t := e.task(ctx, r); t != nil {
		title, body, ident = t.Title, t.Body, t.Identifier
	}
	sb.WriteString("## Task\n\n")
	if ident != "" {
		fmt.Fprintf(&sb, "**%s** (%s)\n\n", title, ident)
	} else {
		fmt.Fprintf(&sb, "**%s**\n\n", title)
	}
	if strings.TrimSpace(body) != "" {
		sb.WriteString(strings.TrimSpace(body))
		sb.WriteString("\n\n")
	}
	if res.Flow.Spec.Description != "" && res.Flow.Spec.Description != body {
		fmt.Fprintf(&sb, "Flow goal: %s\n\n", res.Flow.Spec.Description)
	}
	if e.northStar != nil && r.Project != "" && (n.Type == flow.TypeAgent || n.Type == flow.TypeLLM) {
		sb.WriteString(northstar.Section(e.northStar(ctx, r.Project)))
	}

	visits, _ := e.store.Visits(ctx, r.ID)
	var cur *store.Visit
	for _, v := range visits {
		if v.Seq == seq {
			cur = v
		}
	}
	var prev *store.Visit
	var done []*store.Visit
	for _, v := range visits {
		if v.Seq >= seq {
			break
		}
		// Inside a parallel branch, sibling branches are concurrent work, not
		// earlier steps: show the main path and this branch only.
		if cur != nil && cur.ForkSeq != 0 && v.ForkSeq == cur.ForkSeq && v.Lane != cur.Lane {
			continue
		}
		if v.Status == store.VisitSucceeded {
			done = append(done, v)
			prev = v
		}
	}
	isModelStep := n.Type == flow.TypeAgent || n.Type == flow.TypeLLM
	var pm *ProjectMap
	if isModelStep {
		pm = e.ProjectMap(ctx, r.Project)
	}
	var fullHistoryVisit *store.Visit
	if len(done) > 0 {
		sb.WriteString("## Flow so far\n\n")
		start := 0
		if len(done) > 12 {
			start = len(done) - 12
			sb.WriteString("- …\n")
		}
		for _, v := range done[start:] {
			fmt.Fprintf(&sb, "- %s#%d → %s: %s\n", v.Node, v.Visit, v.Outcome, oneLine(v.Summary, 200))
		}
		sb.WriteString("\n")
		fullHistoryVisit = writeLoopHistory(&sb, done, n.ID, pm)
	}
	if r.Resumes > 0 && seq > r.ResumeSeq {
		writeResume(&sb, r, visits)
	}
	if r.SteerNote != "" && seq > r.SteerSeq {
		fmt.Fprintf(&sb, "## Human steering\n\nA human left this direction while the run was in progress. Follow it:\n\n> %s\n\n",
			strings.ReplaceAll(strings.TrimSpace(r.SteerNote), "\n", "\n> "))
	}
	if isModelStep {
		writeProjectMap(&sb, pm)
		writeLedgerContext(&sb, e.Ledger(ctx, r.Project))
		entries, _ := e.Changelog(ctx, r.Project) // context only: what decodes is enough
		sb.WriteString(ChangelogContext(entries))
		if _, ok := n.Outputs["project_map"]; ok {
			sb.WriteString("## Updating the project map\n\nReturn outputs.project_map: the whole updated map as markdown (at most ~15KB), for every later step and run to start from: " +
				"architecture and data flow, each module and what it owns, entry points, how to run, test and build (exact commands), conventions, " +
				"security and ownership boundaries, and gotchas. Keep what is still true from the current map, fix what changed, add what you learned. " +
				"Return outputs.map_commit: the commit it describes (`git rev-parse HEAD`).\n\n")
		}
		writeLaterSteps(&sb, res, n, done)
		writeConverging(&sb, res, n, done)
	}
	if prev != nil {
		writeBranchResults(&sb, res, visits, prev)
		fmt.Fprintf(&sb, "## Previous step: %s → %s\n\n", prev.Node, prev.Outcome)
		if prev.Summary != "" {
			sb.WriteString(prev.Summary)
			sb.WriteString("\n\n")
		}
		var outputs map[string]any
		json.Unmarshal(prev.Outputs, &outputs)
		if logTail, ok := outputs["log_tail"].(string); ok && logTail != "" {
			delete(outputs, "log_tail")
			fmt.Fprintf(&sb, "Output (tail):\n\n```\n%s\n```\n\n", strings.TrimSpace(tailStr(logTail, 3000)))
		}
		// A clipped or omitted pass cannot replace the Previous step outputs.
		// The log tail stays here, and any map omitted from history is shown above.
		if prev == fullHistoryVisit {
			fmt.Fprintf(&sb, "Outputs: see `%s#%d` in Loop history.\n\n", prev.Node, prev.Visit)
		} else if len(outputs) > 0 {
			b, _ := json.MarshalIndent(outputs, "", "  ")
			fmt.Fprintf(&sb, "Outputs:\n\n```json\n%s\n```\n\n", b)
		}
	}
	c := e.templateContext(ctx, r, res, n)
	if inputs, _ := c["inputs"].(map[string]any); len(inputs) > 0 {
		sb.WriteString("## Inputs\n\n")
		for k, v := range inputs {
			fmt.Fprintf(&sb, "- %s: %s\n", k, tmpl.Stringify(v))
		}
		sb.WriteString("\n")
	}
	if n.Type == flow.TypeAgent && n.Runtime != "" {
		// Models guessed: a web-games QA step used `browse` on one pass and
		// reported "no browser tool is available" on the next, same runtime.
		if rt, ok := e.cfg.Current().Catalog.Runtimes[n.Runtime]; ok && rt.Description != "" {
			fmt.Fprintf(&sb, "## Runtime\n\nThis step runs on `%s`: %s\n\n", n.Runtime, strings.TrimSpace(rt.Description))
		}
	}
	fmt.Fprintf(&sb, "## Branch\n\nWorking on `%s` (base `%s`).", r.Branch, r.Base)
	if res.Repo != "" && (n.Type == flow.TypeAgent || n.Type == flow.TypeCheck) {
		// A web-games agent tried `git fetch`, could not authenticate, and
		// blocked, though its clone was current.
		sb.WriteString(" The checkout is a fresh clone made when this step started, so origin/" + r.Base +
			" (and origin/" + r.Branch + " once pushed) are current. Do not fetch, pull or push (this step has no git credentials). Committing is optional: when you finish, the runner commits anything left in the working tree and pushes the branch.")
	}
	var diff map[string]any
	json.Unmarshal(r.Diff, &diff)
	if f, _ := diff["files_changed"].(float64); f > 0 {
		fmt.Fprintf(&sb, " So far: %v files changed, +%v/-%v lines.", diff["files_changed"], diff["lines_added"], diff["lines_removed"])
	}
	sb.WriteString("\n")
	return sb.String()
}

const branchResultBudget = 4000

// writeBranchResults gives the step after a join what each parallel branch
// found: the join itself only records how it routed, so a repair step after
// it saw one-line summaries and none of the reviewers' findings.
func writeBranchResults(sb *strings.Builder, res *resolve.Resolved, visits []*store.Visit, prev *store.Visit) {
	if j := res.Nodes[prev.Node]; j == nil || j.Type != flow.TypeJoin {
		return
	}
	var fork *store.Visit
	for _, v := range visits {
		if v.Seq < prev.Seq && v.Outcome == flow.OutcomeJoined {
			if f := res.Nodes[v.Node]; f != nil && f.Type == flow.TypeParallel && f.Join == prev.Node {
				fork = v
			}
		}
	}
	if fork == nil {
		return
	}
	var lanes []string
	last := map[string]*store.Visit{}
	for _, v := range visits {
		if v.ForkSeq != fork.Seq || v.Status != store.VisitSucceeded {
			continue
		}
		if _, ok := last[v.Lane]; !ok {
			lanes = append(lanes, v.Lane)
		}
		last[v.Lane] = v
	}
	if len(lanes) == 0 {
		return
	}
	fmt.Fprintf(sb, "## Branch results (%s#%d)\n\nThe latest result of each parallel branch that reached %s:\n\n", fork.Node, fork.Visit, prev.Node)
	for _, lane := range lanes {
		v := last[lane]
		fmt.Fprintf(sb, "### %s#%d → %s\n\n", v.Node, v.Visit, v.Outcome)
		if v.Summary != "" {
			sb.WriteString(headStr(strings.TrimSpace(v.Summary), branchResultBudget))
			sb.WriteString("\n\n")
		}
		var outputs map[string]any
		json.Unmarshal(v.Outputs, &outputs)
		delete(outputs, "log_tail")
		if len(outputs) > 0 {
			b, _ := json.MarshalIndent(outputs, "", "  ")
			fmt.Fprintf(sb, "```json\n%s\n```\n\n", headStr(string(b), branchResultBudget))
		}
	}
}

// writeConverging tells a read-only verification step (QA, review) that runs
// again in a loop how to let the loop end. On web-games two finished features
// never shipped: each QA pass reported a fresh set of small "defects", every
// one went back to implement, and verification ran out of visits.
func writeConverging(sb *strings.Builder, res *resolve.Resolved, n *resolve.Node, done []*store.Visit) {
	for _, g := range n.Grants {
		if g == res.Repo+":write" {
			return // a step that changes the code is not judging it
		}
	}
	passes := 0
	for _, v := range done {
		if v.Node == n.ID {
			passes++
		}
	}
	if passes == 0 {
		return
	}
	if p := res.Project; p != nil && p.Spec.Review != nil && p.Spec.Review.Mode == config.ReviewThorough {
		fmt.Fprintf(sb, "## Another full review\n\nThis step already judged this work %d time(s) (see Loop history). Review everything again, not just the last fixes: "+
			"check that earlier findings are really fixed and look for problems no earlier pass found. "+
			"Block on any real defect (correctness, security, data loss, an acceptance criterion, a test). "+
			"Report polish, nice-to-haves and things this environment cannot verify as non-blocking notes, and choose the passing outcome when nothing real is left.\n\n", passes)
		sb.WriteString(blockingEvidence)
		return
	}
	fmt.Fprintf(sb, "## Converging\n\nThis step already judged this work %d time(s) (see Loop history), and every blocking finding sends it back for another round. "+
		"This time, block only on (1) findings from earlier passes that are still present, or (2) new problems that break an acceptance criterion of the task or a test. "+
		"Report anything else (polish, nice-to-haves, things this environment cannot verify) as non-blocking notes in your summary, and choose the passing outcome when nothing blocks.\n\n", passes)
	sb.WriteString(blockingEvidence)
}

// blockingEvidence keeps repeat reviews honest. On web-games a thorough
// leaderboards review blocked 17 times; the last repairs added regression
// tests showing the reported defects did not exist, and the reviewer raised
// new unreproduced ones until the budget ran out.
const blockingEvidence = "**Evidence for blocking findings.** Back each blocking finding with evidence: a test or command you ran and its output, " +
	"or exact steps with the expected and the observed result, plus the file and line. A suspicion you could not reproduce is a note, not a blocker. " +
	"When a fix step answered an earlier finding with evidence (a regression test that passes, or a reasoned explanation that the behaviour is already correct), " +
	"do not raise it again unless you can show it still fails; record any remaining disagreement as a note. " +
	"Keep earlier findings' identities: refer to each by the ID an earlier pass gave it (or give new ones F1, F2, … continuing the numbering), " +
	"and say for each earlier finding whether it is fixed, still present (with evidence) or withdrawn.\n\n"

// writeLaterSteps lists what the flow still does after this step. On
// web-games, reviewers blocked a change three times over a criterion only the
// production check after deploy could verify, because nothing told them that
// check existed.
func writeLaterSteps(sb *strings.Builder, res *resolve.Resolved, n *resolve.Node, done []*store.Visit) {
	ran := map[string]bool{n.ID: true}
	for _, v := range done {
		ran[v.Node] = true
	}
	var later []string
	seen := map[string]bool{n.ID: true}
	queue := n.Targets()
	for len(queue) > 0 && len(later) < 15 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] || flow.Terminal(id) {
			continue
		}
		seen[id] = true
		m := res.Nodes[id]
		if m == nil {
			continue
		}
		queue = append(queue, m.Targets()...)
		if ran[id] || m.Type == flow.TypeSwitch || m.Type == flow.TypeJoin || m.Type == flow.TypeParallel {
			continue
		}
		kind := firstNonEmpty(m.Preset, m.Action, string(m.Type))
		what := m.Description
		if what == "" && m.Type == flow.TypeCheck {
			what = "runs `" + oneLine(m.Run, 120) + "`"
		}
		later = append(later, fmt.Sprintf("- %s (%s): %s", id, kind, oneLine(what, 160)))
	}
	if len(later) == 0 {
		return
	}
	sb.WriteString("## Later in this flow\n\nSteps that can run after this one. Do not do their work here. If something can only be verified by one of them (CI, a deploy, a check against production), say so rather than blocking on it.\n\n")
	sb.WriteString(strings.Join(later, "\n"))
	sb.WriteString("\n\n")
}

const loopHistoryBudget = 8000

// writeLoopHistory lists every pass of each step that ran more than once, with
// its outputs, so a step in a loop can see all earlier feedback rather than only
// the latest. The step being prepared counts as a pass, so a step on its second
// visit sees its first with outputs. Passes with list outputs from the step
// being revisited are protected: drop other passes first, oldest first within
// each group. If the last pass still does not fit, clip it to the budget.
// It returns the latest protected visit rendered in full, if any.
func writeLoopHistory(sb *strings.Builder, done []*store.Visit, cur string, pm *ProjectMap) *store.Visit {
	count := map[string]int{cur: 1} // the visit being prepared is a pass too
	for _, v := range done {
		count[v.Node]++
	}
	const heading = "## Loop history\n\nEvery pass of the steps that repeated, oldest first. Do not undo fixes made for earlier feedback.\n\n"
	const trimNote = "- … earlier passes trimmed\n"
	type pass struct {
		visit     *store.Visit
		line      string
		protected bool
	}
	var passes []pass
	used := len(heading) + 1 // include the final blank line
	for _, v := range done {
		if count[v.Node] < 2 {
			continue
		}
		p := pass{visit: v, line: fmt.Sprintf("- %s#%d → %s: %s", v.Node, v.Visit, v.Outcome, oneLine(v.Summary, 300))}
		var outputs map[string]any
		json.Unmarshal(v.Outputs, &outputs)
		delete(outputs, "log_tail")
		if pm != nil && v.Node == cur {
			// Omit only map text already rendered in the Project map section.
			if md, ok := outputs["project_map"].(string); ok && strings.TrimSpace(md) == pm.Markdown {
				delete(outputs, "project_map")
			}
		}
		if len(outputs) > 0 {
			if v.Node == cur {
				for _, value := range outputs {
					if _, ok := value.([]any); ok {
						p.protected = true
						break
					}
				}
			}
			b, _ := json.Marshal(outputs)
			text := string(b)
			if !p.protected {
				text = oneLine(text, 800)
			}
			p.line += "\n  outputs: " + text
		}
		used += len(p.line) + 1
		passes = append(passes, p)
	}
	if len(passes) == 0 {
		return nil
	}

	// Mark dropped passes in place so retained passes render in visit order.
	remaining := len(passes)
	for _, protected := range []bool{false, true} {
		for i, p := range passes {
			if used <= loopHistoryBudget || remaining == 1 {
				break
			}
			if p.line == "" || p.protected != protected {
				continue
			}
			if remaining == len(passes) {
				used += len(trimNote)
			}
			used -= len(p.line) + 1
			remaining--
			passes[i].line = ""
		}
	}

	sb.WriteString(heading)
	if remaining < len(passes) {
		sb.WriteString(trimNote)
	}
	var fullVisit *store.Visit
	for _, p := range passes {
		if p.line == "" {
			continue
		}
		if used > loopHistoryBudget { // only one pass remains
			const ellipsis = "…"
			n := len(p.line) - (used - loopHistoryBudget) - len(ellipsis)
			for !utf8.RuneStart(p.line[n]) {
				n--
			}
			p.line = p.line[:n] + ellipsis
		} else if p.protected {
			fullVisit = p.visit
		}
		sb.WriteString(p.line)
		sb.WriteByte('\n')
	}
	sb.WriteByte('\n')
	return fullVisit
}

// writeResume tells steps after a resume why the run stopped and what the
// human who resumed it said.
func writeResume(sb *strings.Builder, r *store.Run, visits []*store.Visit) {
	sb.WriteString("## Resumed\n\nThis run stopped")
	for i := len(visits) - 1; i >= 0; i-- {
		v := visits[i]
		if v.Seq > r.ResumeSeq {
			continue
		}
		if v.Status == store.VisitError || v.Status == store.VisitCanceled {
			fmt.Fprintf(sb, " at %s#%d (%s)", v.Node, v.Visit, oneLine(v.Error, 300))
		} else {
			fmt.Fprintf(sb, " after %s#%d → %s", v.Node, v.Visit, v.Outcome)
		}
		break
	}
	sb.WriteString(" and a human resumed it.")
	if r.ResumeNote != "" {
		fmt.Fprintf(sb, " Their note:\n\n> %s", strings.ReplaceAll(strings.TrimSpace(r.ResumeNote), "\n", "\n> "))
	}
	sb.WriteString("\n\n")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func headStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func tailStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func (e *Engine) evalSwitch(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node) (string, string, error) {
	c, err := e.checkedTemplateContext(ctx, r, res, n)
	if err != nil {
		return "", "", err
	}
	if len(n.Cases) == 0 {
		return n.Default, "All branches finished", nil
	}
	// Pre-populate declared nodes that have not succeeded yet so CEL checks
	// like size(nodes.<id>.history) or nodes.<id>.outcome never fail with
	// "no such key" on an initial pass (template ?? fallbacks keep missing keys).
	if rawNodes, ok := c["nodes"].(map[string]any); ok && res != nil {
		celNodes := make(map[string]any, len(res.Nodes))
		for id := range res.Nodes {
			if v, exists := rawNodes[id]; exists {
				celNodes[id] = v
			} else {
				celNodes[id] = map[string]any{"outcome": "", "summary": "", "outputs": map[string]any{}, "visit": 0, "history": []any{}}
			}
		}
		for id, v := range rawNodes {
			if _, exists := celNodes[id]; !exists {
				celNodes[id] = v
			}
		}
		c["nodes"] = celNodes
	}
	for _, cs := range n.Cases {
		ok, err := resolve.EvalCEL(cs.When, c)
		if err != nil {
			return "", "", rejectf("case %q: %v", cs.When, err)
		}
		if ok {
			return cs.Outcome, fmt.Sprintf("`%s` is true", cs.When), nil
		}
	}
	return n.Default, "No case matched", nil
}

type actionResult struct {
	outcome, summary string
	outputs          map[string]any
	waiting          bool // not finished: summary is progress, poll again later
}

// withText is a non-string `with` value as the action reads it: JSON for a list
// or object (a literal YAML list), fmt for a number or bool.
func withText(v any) string {
	switch v.(type) {
	case []any, map[string]any:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
	}
	return fmt.Sprint(v)
}

func (e *Engine) runAction(ctx context.Context, r *store.Run, res *resolve.Resolved, n *resolve.Node, v *store.Visit) (*actionResult, error) {
	c, err := e.checkedTemplateContext(ctx, r, res, n)
	if err != nil {
		return nil, err
	}
	t, err := e.optionalTask(ctx, r)
	if err != nil {
		return nil, err
	}
	with := map[string]string{}
	for k, v := range n.With {
		if s, ok := v.(string); ok {
			with[k], _ = RenderText(s, c)
		} else {
			with[k] = withText(v)
		}
	}
	// Read dependencies before marking delivery started. A transient database
	// read failure is retryable and must not make a comment look delivered.
	fields := map[string]any{"status": store.VisitRunning}
	if v.StartedAt == 0 {
		fields["started_at"] = store.Now()
	}
	if err := e.store.UpdateVisit(ctx, r.ID, v.Seq, fields); err != nil {
		return nil, err
	}
	// Waiting actions measure from the start on their very first poll too.
	if s, ok := fields["started_at"].(int64); ok {
		v.StartedAt = s
	}
	v.Status = store.VisitRunning
	e.publishVisit(r.ID, v.Seq)
	switch n.Action {
	case "merge_pull_request":
		return e.mergePR(ctx, r, res, v, with)
	case "wait_for_checks":
		return e.pollChecks(ctx, r, res, n, v, with)
	case "wait_for_deploy":
		return e.waitForDeploy(ctx, r, res, v, with)
	case "check_health":
		return e.checkHealth(ctx, r, res, v, with)
	case "run_workflow":
		return e.runWorkflow(ctx, r, res, v, with)
	case "rollback_deploy":
		return e.rollbackDeploy(ctx, r, res, v, with)
	case "query_metrics":
		return e.queryMetrics(ctx, r, res, with)
	case "create_tasks":
		return e.createTasks(ctx, r, res, with)
	case "open_pull_request":
		return e.openPR(ctx, r, res, t, with)
	case "comment_task":
		// Only an intake-linked task (e.g. a Linear issue) has somewhere to post.
		// Otherwise keep the report in ai-flow: a web-games run's failure
		// report was dropped with "No linked task to comment on".
		if t == nil || e.hooks == nil || t.ExternalID == "" {
			body := strings.TrimSpace(with["body"])
			ev := &store.Event{RunID: r.ID, FlowName: r.FlowName, Node: v.Node, Kind: "comment", Message: body}
			if t != nil {
				ev.TaskID = t.ID
			}
			e.store.AddEvent(ctx, ev)
			return &actionResult{outcome: "done", summary: "Recorded the comment on the run (no linked tracker)", outputs: map[string]any{"body": body}}, nil
		}
		if c, ok := e.hooks.(interface {
			Comment(ctx context.Context, t *store.Task, body string) error
		}); ok {
			if err := c.Comment(ctx, t, with["body"]); err != nil {
				return nil, rejectf("comment delivery uncertain: %v; inspect the task before retrying manually", err)
			}
		}
		return &actionResult{outcome: "done", summary: "Commented on " + t.Identifier}, nil
	}
	return nil, rejectf("unknown action %q", n.Action)
}

func (e *Engine) openPR(ctx context.Context, r *store.Run, res *resolve.Resolved, t *store.Task, with map[string]string) (*actionResult, error) {
	cfg := e.cfg.Current()
	// This is a live policy, not a pinned execution default.
	draft, set := with["draft"]
	if cfg.Projects[res.Flow.Metadata.Project].ForbidsDrafts() && set && draft != "false" {
		return nil, rejectf("review.drafts: false forbids draft PRs: omit with.draft or set it to false")
	}
	if e.gh == nil {
		return nil, rejectf("github is not configured")
	}
	g := cfg.Catalog.Grants[res.Repo]
	if g == nil {
		return nil, rejectf("flow has no repo")
	}
	repo, err := github.ParseRepoURL(g.URL)
	if err != nil {
		return nil, rejection{err}
	}
	head, err := e.gh.BranchHead(ctx, repo, r.Branch)
	var api *github.APIError
	if errors.As(err, &api) && api.Status == 404 {
		return nil, rejectf("branch %s has no commits to open a pull request from", r.Branch)
	}
	if err != nil {
		return nil, err
	}
	title := with["title"]
	if title == "" {
		if t != nil {
			title = t.Title
		} else {
			title = res.Flow.Metadata.Name
		}
	}
	body := strings.TrimSpace(with["body"])
	if body == "" && t != nil {
		body = strings.TrimSpace(t.Body)
	}
	footer, err := e.prFooter(ctx, r, t)
	if err != nil {
		return nil, err
	}
	body += "\n\n" + footer
	head, err = e.gh.PrepareCIHead(ctx, repo, r.Branch, head)
	if err != nil {
		return nil, err
	}
	pr, err := e.gh.OpenPR(ctx, repo, r.Branch, r.Base, title, strings.TrimSpace(body), draft == "true", head)
	if err != nil {
		return nil, err
	}
	if err := e.store.UpdateRun(ctx, r.ID, map[string]any{"pr_url": pr.HTMLURL}); err != nil {
		return nil, err
	}
	r.PRURL = pr.HTMLURL
	return &actionResult{outcome: "done", summary: "Opened " + pr.HTMLURL, outputs: map[string]any{"url": pr.HTMLURL, "number": pr.Number}}, nil
}

func (e *Engine) prFooter(ctx context.Context, r *store.Run, t *store.Task) (string, error) {
	var sb strings.Builder
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "Made by [ai-flow](%s/runs/%s) · flow `%s` v%d", strings.TrimSuffix(e.cfg.Current().Env.Server.PublicURL, "/"), r.ID, r.FlowName, r.FlowVersion)
	if t != nil && t.URL != "" {
		fmt.Fprintf(&sb, " · task [%s](%s)", firstNonEmpty(t.Identifier, t.Title), t.URL)
	}
	sb.WriteString("\n\n| Step | Outcome | Summary |\n|---|---|---|\n")
	visits, err := e.store.Visits(ctx, r.ID)
	if err != nil {
		return "", err
	}
	for _, v := range visits {
		if v.Status != store.VisitSucceeded {
			continue
		}
		fmt.Fprintf(&sb, "| %s#%d | %s | %s |\n", v.Node, v.Visit, v.Outcome, strings.ReplaceAll(oneLine(v.Summary, 160), "|", "\\|"))
	}
	return sb.String(), nil
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
