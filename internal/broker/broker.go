// Package broker serves the pod-facing API: the only port node pods can reach.
//
//	POST /v1/exchange     pod identity → bundle (+ grant token)
//	POST /v1/result       node result
//	POST /v1/progress     one-line status for the UI
//	POST /v1/transcript   harness transcript → object store
//	POST /v1/mcp/call     call one granted MCP tool
//	     /llm/v1/...      OpenAI-compatible proxy: model allowlist, budgets, key injection
//	     /git/...         git smart-HTTP proxy: repo + branch policy, token injection
package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/mcpx"
	"github.com/mauza/ai-flow/internal/objstore"
	"github.com/mauza/ai-flow/internal/protocol"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/tmpl"
)

// PodIdentifier maps a projected service-account token to the visit it runs.
type PodIdentifier interface {
	Identify(ctx context.Context, token string) (runID string, seq int, err error)
}

type Broker struct {
	cfg    *config.Config
	store  *store.Store
	engine *engine.Engine
	signer *grant.Signer
	obj    objstore.Store
	hub    *hub.Hub
	pods   PodIdentifier
	mcp    *mcpx.Pool
	http   *http.Client

	transcriptMu     sync.Mutex
	transcriptWrites map[string]*transcriptWrite

	slotsMu sync.Mutex
	slots   map[string]chan struct{} // per catalog model, sized max_concurrency

	graceMu sync.Mutex
	grace   map[string]int // run/seq → calls left after the run's own budget ran out

	onLimit      func(upstream string, retryAfter time.Duration)
	onQuota      func(upstream string, resetIn time.Duration)
	onVisitQuota func(upstream string, visit *store.Visit, receivedAt time.Time, resetIn time.Duration)
}

// SetQuotaHook registers a callback fired when an upstream reports its
// subscription quota is used up (resetIn is zero when it gave no reset time).
func (b *Broker) SetQuotaHook(fn func(upstream string, resetIn time.Duration)) {
	b.onQuota = fn
}

// SetVisitQuotaHook registers the handler for unconfirmed direct-upstream reports.
func (b *Broker) SetVisitQuotaHook(fn func(upstream string, visit *store.Visit, receivedAt time.Time, resetIn time.Duration)) {
	b.onVisitQuota = fn
}

// SetLimitHook registers a callback fired when an upstream returns 429 or
// reports rate/quota exhaustion.
func (b *Broker) SetLimitHook(fn func(upstream string, retryAfter time.Duration)) {
	b.onLimit = fn
}

func New(cfg *config.Config, st *store.Store, e *engine.Engine, s *grant.Signer, obj objstore.Store, h *hub.Hub, pods PodIdentifier, mcp *mcpx.Pool) *Broker {
	return &Broker{cfg: cfg, store: st, engine: e, signer: s, obj: obj, hub: h, pods: pods, mcp: mcp,
		http: &http.Client{Timeout: 0}}
}

func (b *Broker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/exchange", b.exchange)
	mux.HandleFunc("POST /v1/result", b.withDeliveryGrant(b.result))
	mux.HandleFunc("POST /v1/progress", b.withGrant(b.progress))
	mux.HandleFunc("POST /v1/usage", b.withDeliveryGrant(b.usage))
	mux.HandleFunc("POST /v1/limit", func(w http.ResponseWriter, r *http.Request) {
		receivedAt := time.Now()
		b.withGrant(func(w http.ResponseWriter, r *http.Request, c *grant.Claims) {
			b.limit(w, r, c, receivedAt)
		})(w, r)
	})
	mux.HandleFunc("POST /v1/transcript", b.withDeliveryGrant(b.transcript))
	mux.HandleFunc("POST /v1/mcp/call", b.withGrant(b.mcpCall))
	mux.HandleFunc("GET /llm/v1/models", b.withGrant(b.llmModels))
	mux.HandleFunc("POST /llm/v1/chat/completions", b.withGrant(b.llmChat))
	mux.HandleFunc("POST /llm/v1/responses", b.withGrant(b.llmResponses))
	mux.HandleFunc("/git/", b.git)
	return mux
}

type grantHandler func(w http.ResponseWriter, r *http.Request, c *grant.Claims)

func (b *Broker) withGrant(h grantHandler) http.HandlerFunc {
	return b.authorizeGrant(h, false)
}

// Only delivery endpoints may use a terminal visit's grant. Results remain
// idempotent; transcripts can arrive after completion. Token expiry still applies.
func (b *Broker) withDeliveryGrant(h grantHandler) http.HandlerFunc {
	return b.authorizeGrant(h, true)
}

func (b *Broker) authorizeGrant(h grantHandler, delivery bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c, err := b.signer.Verify(tok, "grant")
		if err != nil {
			httpErr(w, 401, "invalid grant: "+err.Error())
			return
		}
		if err := b.checkGrantVisit(r.Context(), c, delivery); err != nil {
			httpErr(w, 403, err.Error())
			return
		}
		h(w, r, c)
	}
}

func (b *Broker) checkGrantVisit(ctx context.Context, c *grant.Claims, delivery bool) error {
	run, err := b.store.GetRun(ctx, c.Run)
	if err != nil {
		return fmt.Errorf("grant run: %w", err)
	}
	v, err := b.store.GetVisit(ctx, c.Run, c.Seq)
	if err != nil {
		return fmt.Errorf("grant visit: %w", err)
	}
	if c.Node != v.Node {
		return fmt.Errorf("grant node does not match visit")
	}
	if delivery {
		return b.checkDeliveryVisit(ctx, run, v)
	}
	return b.checkActiveVisit(ctx, run, v)
}

func (b *Broker) checkActiveVisit(ctx context.Context, run *store.Run, v *store.Visit) error {
	if err := b.checkCurrentVisit(ctx, run, v); err != nil {
		return err
	}
	if v.Deadline > 0 && v.Deadline <= store.Now() {
		return fmt.Errorf("visit %d deadline exceeded", v.Seq)
	}
	return nil
}

// Match the engine's deadline + 60s reconciliation grace, without extending
// any execution capability. Terminal delivery remains scoped to this visit.
const deliveryGrace = time.Minute

func (b *Broker) checkDeliveryVisit(ctx context.Context, run *store.Run, v *store.Visit) error {
	if !flow.PodType(v.Type) {
		return fmt.Errorf("visit %d is not a pod node", v.Seq)
	}
	if v.Status == store.VisitSucceeded || v.Status == store.VisitError || v.Status == store.VisitCanceled {
		return nil
	}
	if err := b.checkCurrentVisit(ctx, run, v); err != nil {
		return err
	}
	if v.Deadline > 0 && store.Now() > v.Deadline+deliveryGrace.Milliseconds() {
		return fmt.Errorf("visit %d delivery grace exceeded", v.Seq)
	}
	return nil
}

func (b *Broker) checkCurrentVisit(ctx context.Context, run *store.Run, v *store.Visit) error {
	if run.Status != store.RunRunning {
		return fmt.Errorf("run %s is %s", run.ID, run.Status)
	}
	if v.Status != store.VisitPending && v.Status != store.VisitRunning {
		return fmt.Errorf("visit %d is %s", v.Seq, v.Status)
	}
	if v.Type != flow.TypeAgent && v.Type != flow.TypeLLM && v.Type != flow.TypeCheck {
		return fmt.Errorf("visit %d is not a pod node", v.Seq)
	}
	if v.ForkSeq != 0 {
		// A branch visit is current while it heads its branch and the parallel
		// visit it belongs to is still the run's active step.
		head, err := b.store.LaneHead(ctx, run.ID, v.ForkSeq, v.Lane)
		if err != nil {
			return err
		}
		fork, err := b.store.LastVisit(ctx, run.ID)
		if err != nil {
			return err
		}
		if head.Seq != v.Seq || fork.Seq != v.ForkSeq || fork.Status != store.VisitRunning {
			return fmt.Errorf("visit %d is not current", v.Seq)
		}
		return nil
	}
	latest, err := b.store.LastVisit(ctx, run.ID)
	if err != nil {
		return err
	}
	if latest.Seq != v.Seq || run.CurrentNode != v.Node {
		return fmt.Errorf("visit %d is not current", v.Seq)
	}
	return nil
}

// ---- exchange ----

func (b *Broker) exchange(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var runID string
	var seq int
	if pt := r.Header.Get("X-Pod-Token"); pt != "" {
		if b.pods == nil {
			httpErr(w, 401, "pod tokens are not accepted in local mode")
			return
		}
		var err error
		runID, seq, err = b.pods.Identify(ctx, pt)
		if err != nil {
			httpErr(w, 401, "pod identity: "+err.Error())
			return
		}
	} else {
		c, err := b.signer.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "launch")
		if err != nil {
			httpErr(w, 401, "invalid launch token: "+err.Error())
			return
		}
		runID, seq = c.Run, c.Seq
	}
	bundle, err := b.buildBundle(ctx, runID, seq)
	if err != nil {
		slog.Warn("exchange refused", "run", runID, "seq", seq, "err", err)
		httpErr(w, 403, err.Error())
		return
	}
	writeJSON(w, 200, bundle)
}

func (b *Broker) buildBundle(ctx context.Context, runID string, seq int) (*protocol.Bundle, error) {
	run, err := b.store.GetRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", runID, err)
	}
	v, err := b.store.GetVisit(ctx, runID, seq)
	if err != nil {
		return nil, fmt.Errorf("visit %d: %w", seq, err)
	}
	if err := b.checkActiveVisit(ctx, run, v); err != nil {
		return nil, err
	}
	res, err := b.engine.Resolved(ctx, run)
	if err != nil {
		return nil, err
	}
	n := res.Nodes[v.Node]
	if n == nil {
		return nil, fmt.Errorf("node %s not in flow", v.Node)
	}

	claims := grant.Claims{Kind: "grant", Run: run.ID, Seq: v.Seq, Node: n.ID, Branch: run.Branch}
	bundle := &protocol.Bundle{
		RunID: run.ID, Seq: v.Seq, Node: n.ID, Visit: v.Visit, Type: n.Type,
		PodURL:         strings.TrimSuffix(b.cfg.Current().Env.Server.PodURL, "/"),
		Outcomes:       n.Outcomes,
		Outputs:        n.Outputs,
		ResultSchema:   resolve.ResultSchema(n),
		Harness:        n.Harness,
		TimeoutSeconds: int(n.Timeout.Duration.Seconds()),
	}
	for _, gr := range n.Grants {
		name, _, _ := strings.Cut(gr, ":")
		if g := b.cfg.Current().Catalog.Grants[name]; g != nil && g.Kind == config.GrantSecret && g.Env != "" && !slices.Contains(bundle.SecretEnv, g.Env) {
			bundle.SecretEnv = append(bundle.SecretEnv, g.Env)
		}
	}
	tc := b.engine.TemplateContext(ctx, run, res, n)
	if task, ok := tc["task"].(map[string]any); ok {
		bundle.Task = protocol.Task{Title: str(task["title"]), Body: str(task["body"]), URL: str(task["url"]), Identifier: str(task["identifier"])}
	}
	bundle.Prompt, _ = engine.RenderText(n.Prompt, tc)
	bundle.Context = b.engine.ContextMarkdown(ctx, run, res, n, v.Seq)

	// Every pod node may read the flow's repo; writing needs repo:write.
	if g := b.cfg.Current().Catalog.Grants[res.Repo]; g != nil {
		repo, err := github.ParseRepoURL(g.URL)
		if err != nil {
			return nil, err
		}
		claims.Repo = repo.Host + "/" + repo.Owner + "/" + repo.Name
		for _, gr := range n.Grants {
			if gr == res.Repo+":write" {
				claims.Write = true
			}
		}
		bundle.Repo = &protocol.RepoAccess{
			CloneURL:    bundle.PodURL + "/git/" + claims.Repo + ".git",
			Branch:      run.Branch,
			Base:        run.Base,
			Write:       claims.Write,
			AuthorName:  b.cfg.Current().Env.Git.AuthorName,
			AuthorEmail: b.cfg.Current().Env.Git.AuthorEmail,
			IncludeDiff: n.Type == flow.TypeLLM,
		}
	}

	if n.Type == flow.TypeLLM || n.Type == flow.TypeAgent {
		models := append([]string{n.LLM.Model}, n.LLM.Fallbacks...)
		access := &protocol.LLMAccess{BaseURL: bundle.PodURL + "/llm/v1", Config: n.LLM}
		for _, name := range models {
			m := b.cfg.Current().Catalog.Models[name]
			if m == nil {
				continue
			}
			up := b.cfg.Current().Env.LLM.Upstreams[m.Upstream]
			claims.Models = append(claims.Models, name)
			access.Models = append(access.Models, protocol.ModelInfo{
				Name: name, UpstreamModel: m.Model, UpstreamType: up.Type,
				ContextTokens: m.ContextTokens, Reasoning: m.Reasoning,
				ThinkingFormat: m.ThinkingFormat, MaxOutputTokens: m.MaxOutputTokens,
			})
		}
		bundle.LLM = access
	}
	if n.Type == flow.TypeAgent {
		bundle.Tools = runner.AgentTools(bundle.Repo == nil || bundle.Repo.Write)
		h := b.cfg.Current().Catalog.Harnesses[n.Harness]
		bundle.Agent = &protocol.AgentSetup{Instructions: h.Instructions, Settings: h.Settings}
		if res.Project != nil {
			bundle.Agent.ProjectInstructions = res.Project.Spec.Agent.Instructions
		}
		if n.UsesPiFallback(b.cfg.Current()) {
			pi := b.cfg.Current().Catalog.Harnesses["pi"]
			bundle.FallbackAgent = &protocol.AgentSetup{
				Instructions: pi.Instructions, Settings: pi.Settings,
				ProjectInstructions: bundle.Agent.ProjectInstructions,
			}
		}
		bundle.Skills = map[string]protocol.SkillDir{}
		for _, s := range n.Skills {
			if sk := b.cfg.Current().Catalog.Skills[s]; sk != nil {
				bundle.Skills[s] = protocol.SkillDir{Files: sk.Files}
			}
		}
		for _, gr := range n.Grants {
			name, _, _ := strings.Cut(gr, ":")
			g := b.cfg.Current().Catalog.Grants[name]
			if g == nil || g.Kind != config.GrantMCP {
				continue
			}
			tools, err := b.mcp.Tools(ctx, g.Server)
			if err != nil {
				return nil, fmt.Errorf("mcp server %s: %w", g.Server, err)
			}
			for _, t := range tools {
				if len(g.Tools) > 0 && !slices.Contains(g.Tools, t.Name) {
					continue
				}
				claims.MCP = append(claims.MCP, g.Server+"/"+t.Name)
				bundle.MCP = append(bundle.MCP, protocol.MCPTool{Server: g.Server, Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
			}
		}
	}
	if n.Type == flow.TypeCheck {
		bundle.Check = &protocol.CheckSpec{Run: n.Run, ExitCodes: resolve.CheckExitCodes(&n.Node)}
		if inputs, _ := tc["inputs"].(map[string]any); len(inputs) > 0 {
			bundle.Check.Inputs = map[string]string{}
			for k, v := range inputs {
				bundle.Check.Inputs[k] = tmpl.Stringify(v)
			}
		}
	}

	ttl := n.Timeout.Duration + 30*time.Minute
	bundle.Grant, err = b.signer.Mint(claims, ttl)
	if err != nil {
		return nil, err
	}
	fields := map[string]any{"status": store.VisitRunning, "prompt": bundle.Prompt, "progress": "Starting"}
	if v.StartedAt == 0 {
		fields["started_at"] = store.Now()
	}
	if len(claims.Models) > 0 {
		fields["model"] = claims.Models[0]
	}
	if err := b.checkGrantVisit(ctx, &claims, false); err != nil {
		return nil, err
	}
	ok, err := b.store.UpdateVisitIf(ctx, run.ID, v.Seq, []string{store.VisitPending, store.VisitRunning}, fields)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("visit finished during exchange")
	}
	b.hub.Publish(hub.Event{Type: "visit", ID: run.ID, Seq: v.Seq})
	return bundle, nil
}

// ---- results ----

func (b *Broker) result(w http.ResponseWriter, r *http.Request, c *grant.Claims) {
	var res protocol.Result
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&res); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	unlock, err := b.lockTranscript(ctx, transcriptPrefix(c))
	if err != nil {
		httpErr(w, http.StatusRequestTimeout, err.Error())
		return
	}
	defer unlock()
	if err := b.checkGrantVisit(ctx, c, true); err != nil {
		httpErr(w, http.StatusForbidden, err.Error())
		return
	}
	v, err := b.store.GetVisit(ctx, c.Run, c.Seq)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if v.Status != store.VisitPending && v.Status != store.VisitRunning {
		// Retried delivery is a no-op even if its artifact has since gone away.
		writeJSON(w, http.StatusOK, map[string]any{"accepted": false})
		return
	}
	if res.TranscriptKey != "" {
		if !validResultTranscriptKey(c, res.TranscriptKey) {
			httpErr(w, http.StatusBadRequest, "transcript_key must name a final upload for this visit")
			return
		}
		data, err := b.obj.Get(ctx, res.TranscriptKey)
		if errors.Is(err, objstore.ErrNotFound) {
			httpErr(w, http.StatusBadRequest, "final transcript was not uploaded")
			return
		}
		if err != nil {
			httpErr(w, http.StatusBadGateway, "read final transcript: "+err.Error())
			return
		}
		if protocol.FinalTranscriptKey(c.Run, c.Seq, c.Node, data) != res.TranscriptKey {
			httpErr(w, http.StatusBadRequest, "final transcript content does not match its key")
			return
		}
	}
	outputs, _ := json.Marshal(res.Outputs)
	fields := map[string]any{
		"outcome": res.Outcome, "outputs": string(outputs), "summary": res.Summary, "error": res.Error,
		"commit_sha": res.Commit, "log_tail": res.LogTail, "finished_at": store.Now(), "progress": "",
		"transcript_key": res.TranscriptKey,
	}
	if res.Error != "" {
		fields["status"] = store.VisitError
	} else {
		fields["status"] = store.VisitSucceeded
	}
	ok, err := b.store.UpdateVisitIf(ctx, c.Run, c.Seq, []string{store.VisitPending, store.VisitRunning}, fields)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !ok {
		// Already finished (timed out or canceled): accept so the pod exits cleanly.
		writeJSON(w, 200, map[string]any{"accepted": false})
		return
	}
	if res.Diff != nil {
		d, _ := json.Marshal(res.Diff)
		b.store.UpdateRun(ctx, c.Run, map[string]any{"diff": string(d)})
	}
	b.hub.Publish(hub.Event{Type: "visit", ID: c.Run, Seq: c.Seq})
	b.engine.Wake()
	writeJSON(w, 200, map[string]any{"accepted": true})
}

func (b *Broker) progress(w http.ResponseWriter, r *http.Request, c *grant.Claims) {
	var p protocol.Progress
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&p); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	ok, err := b.store.UpdateVisitIf(r.Context(), c.Run, c.Seq, []string{store.VisitPending, store.VisitRunning}, map[string]any{"progress": p.Text})
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if ok {
		b.hub.Publish(hub.Event{Type: "progress", ID: c.Run, Seq: c.Seq, Text: p.Text})
	}
	w.WriteHeader(204)
}

// usage records token usage reported by a direct-upstream harness (such as
// antigravity) that does not proxy LLM requests through /llm/v1, and reports
// back whether the run or step budget has been exceeded.
func (b *Broker) usage(w http.ResponseWriter, r *http.Request, c *grant.Claims) {
	var u protocol.UsageReport
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&u); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	modelName := u.Model
	if modelName == "" && len(c.Models) > 0 {
		modelName = c.Models[0]
	}
	if !c.AllowsModel(modelName) {
		httpErr(w, 403, fmt.Sprintf("model %q is not granted to this node", modelName))
		return
	}
	var cost float64
	if m := b.cfg.Current().Catalog.Models[modelName]; m != nil {
		cost = float64(u.TokensIn)*m.InputPer1M/1e6 + float64(u.TokensOut)*m.OutputPer1M/1e6
	}
	if u.TokensIn > 0 || u.TokensOut > 0 || u.TokensCached > 0 {
		if err := b.store.AddUsage(r.Context(), c.Run, c.Seq, modelName, u.TokensIn, u.TokensOut, u.TokensCached, cost); err != nil {
			slog.Warn("record direct usage", "err", err)
		}
	}
	resp := protocol.UsageResponse{}
	if msg, soft, _, err := b.overBudget(r.Context(), c); err == nil && msg != "" {
		resp.OverBudget = true
		resp.Soft = soft
		resp.Message = msg
	}
	writeJSON(w, 200, resp)
}

// limit records a quota or rate limit that a direct-upstream harness (such as
// antigravity) hit, since its calls do not pass through /llm/v1.
func (b *Broker) limit(w http.ResponseWriter, r *http.Request, c *grant.Claims, receivedAt time.Time) {
	var lr protocol.LimitReport
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&lr); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if lr.Kind != flow.LimitQuotaExhausted && lr.Kind != flow.LimitRateLimited {
		httpErr(w, 400, "kind must be quota_exhausted or rate_limited")
		return
	}
	// The grant is active (withGrant) but may cover fallback models on other
	// upstreams: only the visit's pinned primary model, when it runs on a
	// direct-upstream harness, says which upstream this pod can speak for.
	v, err := b.store.GetVisit(r.Context(), c.Run, c.Seq)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	cfg := b.cfg.Current()
	m := cfg.Catalog.Models[v.Model]
	if v.Type != flow.TypeAgent || m == nil || !cfg.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
		httpErr(w, 403, "visit does not run on a direct-upstream harness")
		return
	}
	// Clamp before the Duration conversion: seconds*1e9 overflows int64.
	secs := min(max(lr.ResetAfterSeconds, 0), int64(quota.MaxExhaustedFor/time.Second))
	if lr.Kind == flow.LimitQuotaExhausted {
		if b.onVisitQuota != nil {
			b.onVisitQuota(m.Upstream, v, receivedAt, time.Duration(secs)*time.Second)
		}
	} else {
		b.reportLimit(m.Upstream, lr.Kind, 0)
	}
	w.WriteHeader(204)
}

// reportLimit tells the limit hooks an upstream is rate limited or out of quota.
func (b *Broker) reportLimit(upstream, kind string, resetIn time.Duration) {
	if kind == flow.LimitQuotaExhausted {
		if b.onQuota != nil {
			b.onQuota(upstream, resetIn)
		}
	} else if b.onLimit != nil {
		b.onLimit(upstream, 0)
	}
}

func (b *Broker) mcpCall(w http.ResponseWriter, r *http.Request, c *grant.Claims) {
	var call protocol.MCPCall
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&call); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if !c.AllowsMCP(call.Server, call.Tool) {
		httpErr(w, 403, fmt.Sprintf("%s/%s is not granted to this node", call.Server, call.Tool))
		return
	}
	res, err := b.mcp.Call(r.Context(), call.Server, call.Tool, call.Arguments)
	if err != nil {
		httpErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

// ---- helpers ----

func httpErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
