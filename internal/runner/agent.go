package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/protocol"
)

// DefaultAgentTools are pi's built-in tools an agent node gets.
var DefaultAgentTools = []string{"read", "bash", "edit", "write", "grep", "find", "ls"}

// AgentTools are the built-in tools for an agent node: a step that may not
// write the repository gets no file-editing tools.
func AgentTools(write bool) []string {
	if write {
		return DefaultAgentTools
	}
	return slices.DeleteFunc(slices.Clone(DefaultAgentTools), func(t string) bool { return t == "edit" || t == "write" })
}

// RepoSkillDirs are where a repository keeps its own skills, one directory
// per skill with a SKILL.md, in the layouts other agents use too.
var RepoSkillDirs = []string{".agents/skills", ".claude/skills"}

func (r *Runner) runAgent(ctx context.Context) *protocol.Result {
	b := r.b
	name := b.Harness
	if name == "" {
		name = "pi"
	}
	h, ok := Harnesses[name]
	if !ok {
		return &protocol.Result{Error: fmt.Sprintf("harness %q is not supported", name)}
	}
	if b.LLM == nil || len(b.LLM.Models) == 0 {
		return &protocol.Result{Error: "agent node has no model"}
	}
	if cfg := b.LLM.Config; cfg != nil && cfg.Limits != nil {
		var settings map[string]any
		if b.Agent != nil {
			settings = b.Agent.Settings
		}
		for _, limit := range cfg.Limits.DispatchLimits() {
			if limit.Value == nil {
				continue
			}
			if *limit.Value <= 0 {
				return &protocol.Result{Error: limit.Name + " must be a positive integer"}
			}
			if err := flow.ValidateDispatchLimitHarness(limit.Name, name, settings); err != nil {
				return &protocol.Result{Error: err.Error()}
			}
		}
	}
	shim := NewShim(b.LLM, b.Grant)
	shimURL, err := shim.Start()
	if err != nil {
		return &protocol.Result{Error: err.Error()}
	}
	defer shim.Close()
	r.shim = shim
	defer func() { r.shim = nil }()

	flowDir := filepath.Join(r.work, "flow")
	s := &agentSession{
		b:          b,
		dir:        flowDir,
		home:       filepath.Join(flowDir, "home"),
		repo:       r.repo,
		shimURL:    shimURL,
		resultPath: filepath.Join(flowDir, "result.json"),
		bundlePath: filepath.Join(flowDir, "bundle.json"),
		sysPath:    filepath.Join(flowDir, "system.md"),
	}
	if s.repo == "" {
		s.repo = flowDir
	}
	if err := os.MkdirAll(s.home, 0o755); err != nil {
		return &protocol.Result{Error: err.Error()}
	}
	os.Remove(s.resultPath)
	skillDirs, err := writeSkills(filepath.Join(flowDir, "skills"), b.Skills)
	if err != nil {
		return &protocol.Result{Error: err.Error()}
	}
	s.skills = append(skillDirs, repoSkills(r.repo, b.Skills)...)
	if err := writeJSONFile(s.bundlePath, map[string]any{
		"outcomes":      b.Outcomes,
		"result_schema": b.ResultSchema,
		"mcp":           b.MCP,
		"pod_url":       b.PodURL,
		"node":          b.Node,
	}); err != nil {
		return &protocol.Result{Error: err.Error()}
	}
	setup := func(h harness) ([]string, error) {
		s.system = agentSystemPrompt(s.b, h.finishTool())
		if err := os.WriteFile(s.sysPath, []byte(s.system), 0o644); err != nil {
			return nil, err
		}
		extra, err := h.setup(s)
		if err != nil {
			return nil, fmt.Errorf("%s setup: %w", name, err)
		}
		env := append(cleanEnv(b.SecretEnv...),
			"HOME="+s.home,
			"NO_COLOR=1",
			"AI_FLOW_BUNDLE="+s.bundlePath,
			"AI_FLOW_RESULT="+s.resultPath,
			"AI_FLOW_GRANT="+b.Grant,
		)
		return append(env, extra...), nil
	}
	env, err := setup(h)
	if err != nil {
		return &protocol.Result{Error: err.Error()}
	}

	transcript := &transcriptCapture{}
	finishUploads := r.startTranscriptUploads(transcript, transcriptUploadInterval)
	defer finishUploads()
	stop := shim.StopInfo
	resultPath := s.resultPath
	finish := h.finishTool()

	prompt := b.Prompt
	var runErr error
	var onStart func()
	limitTries, limitWaited := map[string]int{}, time.Duration(0)
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if shim.checkDispatchBudget(false) != nil {
				break
			}
			prompt = fmt.Sprintf("You have not called %s yet. Call %s now with the outcome (one of: %s), a short summary, and the outputs.", finish, finish, strings.Join(b.Outcomes, ", "))
			r.progress("Asking the agent to finish")
		}
		runErr = r.runHarness(ctx, h, h.args(s, prompt, attempt > 0), env, transcript, shim, onStart)
		onStart = nil
		if _, err := os.Stat(resultPath); err == nil || stop() != nil || ctx.Err() != nil {
			break
		}
		if name == "antigravity" {
			previousModel := s.model().Name
			if r.directLimit(ctx, shim, runErr, limitTries, &limitWaited) {
				model := shim.currentModelInfo()
				if model.Name == previousModel {
					attempt-- // retry the same harness invocation
					continue
				}
				// A model switch starts a fresh harness conversation in the same
				// checkout. The shim keeps the visit's accumulated budget.
				fallbackBundle, fallbackLLM := *b, *b.LLM
				fallbackLLM.Models = []protocol.ModelInfo{model}
				fallbackBundle.LLM = &fallbackLLM
				if model.UpstreamType != "antigravity" {
					name, h = "pi", Harnesses["pi"]
					fallbackBundle.Agent = b.FallbackAgent
				}
				s.b = &fallbackBundle
				message := fmt.Sprintf("Switched from %s to %s (%s) after a model limit", previousModel, model.Name, name)
				onStart = func() {
					line, _ := json.Marshal(map[string]string{"type": "model_fallback", "message": message})
					transcript.record(line)
					r.progress(message)
				}
				r.setLastStop("")
				env, err = setup(h)
				if err != nil {
					return &protocol.Result{Error: err.Error()}
				}
				attempt, prompt, finish = -1, b.Prompt, h.finishTool()
			} else if stop() != nil || ctx.Err() != nil {
				break
			}
		}
	}

	// Out of token or turn budget: one short last turn to report what it has. A
	// read-only web-games investigation hit its 3M cap after mapping most of
	// the repo and returned nothing at all.
	if st := stop(); st != nil && st.Kind == flow.LimitBudgetExceeded && !st.hard() && st.Action == flow.ActFail && ctx.Err() == nil {
		if _, err := os.Stat(resultPath); err != nil {
			limit := 0 // the run's own budget stops steps without limits too
			if b.LLM.Config != nil && b.LLM.Config.Limits != nil {
				limit = b.LLM.Config.Limits.Tokens
			}
			if shim.Grace(max(int64(limit)*15/100, 150000)) {
				r.progress("Out of token budget; asking the agent to report what it has")
				runErr = r.runHarness(ctx, h, h.args(s, fmt.Sprintf(
					"You have used up your budget (tokens or turns). Do no more work: call %s now with the outcome (one of: %s) that fits what you have, a summary that says the step stopped at its budget and what is still undone, and the outputs you can fill.",
					finish, strings.Join(b.Outcomes, ", ")), true), env, transcript, shim, nil)
			}
		}
	}
	if _, err := os.Stat(resultPath); err == nil && stop() == nil {
		// The grace turn reported: use its result below.
	} else if st := stop(); st != nil {
		return st.result(b.Node)
	}
	res, err := readResult(resultPath)
	if err != nil {
		if ctx.Err() != nil {
			return &protocol.Result{Error: "node timed out before calling flow_finish"}
		}
		msg := "agent finished without calling flow_finish"
		if runErr != nil {
			msg += ": " + runErr.Error()
		}
		r.progressMu.Lock()
		if r.lastStop != "" && r.lastStop != "toolUse" && r.lastStop != "tool-calls" {
			// e.g. "length" (output cap), "error: context window exceeded".
			msg += fmt.Sprintf(" (last model reply ended with %s)", r.lastStop)
		}
		r.progressMu.Unlock()
		return &protocol.Result{Error: msg}
	}
	return res
}

func (r *Runner) setLastStop(s string) {
	r.progressMu.Lock()
	r.lastStop = s
	r.progressMu.Unlock()
}

// reportDirectUsage records one model step's usage from a direct-upstream
// harness (like antigravity) both locally on the shim (turn/token limits) and
// on the control plane (run/visit totals and run/project budgets).
func (r *Runner) reportDirectUsage(in, out, cached int64) {
	if r.shim != nil {
		r.shim.RecordDirectUsage(in, out, cached)
	}
	if r.b == nil || r.podURL == "" {
		return
	}
	model := ""
	if r.shim != nil {
		model = r.shim.CurrentModel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var resp protocol.UsageResponse
	if err := r.post(ctx, "/v1/usage", protocol.UsageReport{
		Model: model, TokensIn: in, TokensOut: out, TokensCached: cached,
	}, &resp); err != nil {
		slog.Warn("report direct usage", "err", err)
		return
	}
	if resp.OverBudget && r.shim != nil {
		r.shim.SignalBudget(resp.Message)
	}
}

func (r *Runner) runHarness(ctx context.Context, h harness, args, env []string, transcript *transcriptCapture, shim *Shim, onStart func()) error {
	bin := h.binary()
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		select {
		case <-cctx.Done():
		case <-shim.Done():
			cancel()
		}
	}()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Dir = r.repo
	if cmd.Dir == "" {
		cmd.Dir = filepath.Join(r.work, "flow")
	}
	cmd.Env = env
	cmd.Stdin = nil // codex reads a piped stdin as part of the prompt
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	events := &piEventWriter{r: r, transcript: transcript, onLine: func(line []byte) { h.event(r, line) }}
	cmd.Stdout = events
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", filepath.Base(bin), err)
	}
	if onStart != nil {
		onStart()
	}
	r.progress("Agent started")
	err := cmd.Wait()
	if events.size > 0 {
		events.finishLine()
	}
	if err != nil && ctx.Err() == nil && cctx.Err() == nil {
		slog.Warn("harness exited", "harness", bin, "err", err, "stderr", tail(stderr.String(), 2000))
		return fmt.Errorf("%s: %v: %s", filepath.Base(bin), err, tail(strings.TrimSpace(stderr.String()), 500))
	}
	return nil
}

// piProgress turns tool calls and assistant text into progress lines.
func (r *Runner) piProgress(line []byte) {
	// Updates repeat the whole message per token; decoding them all is quadratic.
	if bytes.HasPrefix(line, messageUpdatePrefix) {
		return
	}
	var ev struct {
		Type     string          `json:"type"`
		ToolName string          `json:"toolName"`
		Args     json.RawMessage `json:"args"`
		Message  *struct {
			Role         string `json:"role"`
			StopReason   string `json:"stopReason"`
			ErrorMessage string `json:"errorMessage"`
			Content      []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "tool_execution_start":
		r.progress(describeToolCall(ev.ToolName, ev.Args))
	case "message_end":
		if ev.Message != nil && ev.Message.Role == "assistant" {
			stop := ev.Message.StopReason
			if ev.Message.ErrorMessage != "" {
				stop += ": " + firstLine(ev.Message.ErrorMessage)
			}
			r.progressMu.Lock()
			r.lastStop = stop
			r.progressMu.Unlock()
			for _, c := range ev.Message.Content {
				if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
					r.progress(firstLine(c.Text))
					break
				}
			}
		}
	}
}

func describeToolCall(tool string, raw json.RawMessage) string {
	var args map[string]any
	json.Unmarshal(raw, &args)
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k].(string); ok && v != "" {
				return firstLine(v)
			}
		}
		return ""
	}
	switch tool {
	case "bash":
		return "$ " + pick("command")
	case "read", "write", "edit":
		return tool + " " + pick("path", "file_path", "filePath")
	case "grep", "find", "ls", "glob", "list":
		return tool + " " + pick("pattern", "path")
	case "flow_finish":
		return "Finishing: " + pick("outcome")
	}
	return tool
}

func agentSystemPrompt(b *protocol.Bundle, finish string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n# You are one step in an automated flow\n\n")
	fmt.Fprintf(&sb, "This step is %q (attempt %d). Other steps handle the rest of the task: do only what this step asks.\n", b.Node, b.Visit)
	sb.WriteString("Nobody will answer questions. Work autonomously with the tools you have.\n\n")
	sb.WriteString("## How to finish\n\n")
	fmt.Fprintf(&sb, "When the step is done, call the `%s` tool exactly once with:\n", finish)
	fmt.Fprintf(&sb, "- `outcome`: one of %s\n", quoteList(b.Outcomes))
	sb.WriteString("- `summary`: one or two sentences on what you did and why you chose that outcome\n")
	if len(b.Outputs) > 0 {
		sb.WriteString("- `outputs`: an object with these fields:\n")
		keys := make([]string, 0, len(b.Outputs))
		for k := range b.Outputs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t, _ := json.Marshal(b.Outputs[k])
			fmt.Fprintf(&sb, "  - `%s`: %s\n", k, t)
		}
	} else {
		sb.WriteString("- `outputs`: {} (this step declares no outputs)\n")
	}
	fmt.Fprintf(&sb, "\nIf you cannot complete the step, still call %s with the outcome that fits best.\n", finish)
	if b.Repo != nil {
		if b.Repo.Write {
			sb.WriteString("Do not run `git push`. You may commit; anything left uncommitted is committed and pushed for you after you finish.\n")
		} else {
			sb.WriteString("This step is read-only: do not modify files in the repository.\n")
		}
	}
	if strings.TrimSpace(b.Context) != "" {
		sb.WriteString("\n## Context\n\n")
		sb.WriteString(b.Context)
		sb.WriteString("\n")
	}
	return sb.String()
}

func quoteList(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = "`" + x + "`"
	}
	return strings.Join(q, ", ")
}

// writePiConfig writes pi's agent directory: the shim as its only provider,
// settings, and the harness and project instructions as the global AGENTS.md.
func writePiConfig(dir, shimURL string, m protocol.ModelInfo, setup *protocol.AgentSetup) error {
	if setup == nil {
		setup = &protocol.AgentSetup{}
	}
	ctx := m.ContextTokens
	if ctx == 0 {
		ctx = 100000
	}
	maxOut := m.MaxOutputTokens
	if maxOut == 0 {
		maxOut = 16384
	}
	// Without a thinking format pi sends no thinking parameter at all, so
	// endpoints that reject one keep working.
	compat := map[string]any{"supportsDeveloperRole": false, "supportsReasoningEffort": m.ThinkingFormat == "reasoning_effort"}
	if m.ThinkingFormat != "" && m.ThinkingFormat != "reasoning_effort" {
		compat["thinkingFormat"] = m.ThinkingFormat
	}
	models := map[string]any{
		"providers": map[string]any{
			"ai-flow": map[string]any{
				"baseUrl": shimURL,
				"api":     "openai-completions",
				"apiKey":  "ai-flow",
				"compat":  compat,
				"models": []map[string]any{{
					"id":            m.Name,
					"name":          m.Name,
					"reasoning":     m.Reasoning,
					"input":         []string{"text"},
					"contextWindow": ctx,
					"maxTokens":     maxOut,
					"cost":          map[string]any{"input": 0, "output": 0, "cacheRead": 0, "cacheWrite": 0},
				}},
			},
		},
	}
	if err := writeJSONFile(filepath.Join(dir, "models.json"), models); err != nil {
		return err
	}
	// The shim owns retries and fallbacks (the step's on_limit policy), and
	// every request counts as a turn, so pi and its HTTP client never retry.
	settings := map[string]any{
		"quietStartup": true,
		"retry":        map[string]any{"enabled": false, "provider": map[string]any{"maxRetries": 0}},
	}
	mergeSettings(settings, setup.Settings)
	if err := writeJSONFile(filepath.Join(dir, "settings.json"), settings); err != nil {
		return err
	}
	var parts []string
	if s := strings.TrimSpace(setup.Instructions); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(setup.ProjectInstructions); s != "" {
		parts = append(parts, "# Project instructions\n\n"+s)
	}
	if len(parts) == 0 {
		return nil
	}
	return os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(strings.Join(parts, "\n\n")+"\n"), 0o644)
}

// mergeSettings merges src into dst; nested objects merge key by key.
func mergeSettings(dst, src map[string]any) {
	for k, v := range src {
		sub, ok := v.(map[string]any)
		cur, isMap := dst[k].(map[string]any)
		if ok && isMap {
			mergeSettings(cur, sub)
			continue
		}
		dst[k] = v
	}
}

// repoSkills lists the repository's own skill directories, skipping names the
// node already has from the catalog and repeats across layouts.
func repoSkills(repo string, granted map[string]protocol.SkillDir) []string {
	if repo == "" {
		return nil
	}
	seen := map[string]bool{}
	for name := range granted {
		seen[name] = true
	}
	var dirs []string
	for _, root := range RepoSkillDirs {
		entries, err := os.ReadDir(filepath.Join(repo, root))
		if err != nil {
			continue
		}
		for _, e := range entries {
			dir := filepath.Join(repo, root, e.Name())
			if !e.IsDir() || seen[e.Name()] {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
				continue
			}
			seen[e.Name()] = true
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func writeSkills(root string, skills map[string]protocol.SkillDir) ([]string, error) {
	var dirs []string
	names := make([]string, 0, len(skills))
	for n := range skills {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		dir := filepath.Join(root, name)
		for rel, content := range skills[name].Files {
			p := filepath.Join(dir, filepath.Clean("/"+rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return nil, err
			}
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

func readResult(path string) (*protocol.Result, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var res protocol.Result
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func writeJSONFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// MCPToolName is the pi tool name for a granted MCP tool.
func MCPToolName(server, tool string) string {
	clean := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
				return r
			}
			return '_'
		}, s)
	}
	return clean(server) + "__" + clean(tool)
}

// cleanEnv passes through only what a harness needs from the pod environment.
func cleanEnv(approved ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "PATH", "LANG", "LC_ALL", "TZ", "TERM", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_PATH", "GOPATH", "GOCACHE", "GOMODCACHE", "NPM_CONFIG_CACHE", "PYTHONPATH":
			out = append(out, kv)
		default:
			if slices.Contains(approved, k) {
				out = append(out, kv)
			}
		}
	}
	return out
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
