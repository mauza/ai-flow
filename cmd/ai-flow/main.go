// Command ai-flow: plan tasks into flows and run them as Kubernetes Jobs.
//
//	ai-flow server   -config deploy/config [-config local.yaml] [-local]
//	ai-flow node                         (entrypoint of every node pod)
//	ai-flow validate -config deploy/config flow.yaml
//	ai-flow plan     -config deploy/config -project sandbox -title "..." [-body "..."]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	releasecatalog "github.com/mauza/ai-flow/deploy/config"
	"github.com/mauza/ai-flow/internal/antigravity"
	"github.com/mauza/ai-flow/internal/app"
	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/intake"
	"github.com/mauza/ai-flow/internal/launcher"
	"github.com/mauza/ai-flow/internal/llm"
	"github.com/mauza/ai-flow/internal/mcpdemo"
	"github.com/mauza/ai-flow/internal/mcpserver"
	"github.com/mauza/ai-flow/internal/mcpx"
	"github.com/mauza/ai-flow/internal/notify"
	"github.com/mauza/ai-flow/internal/objstore"
	"github.com/mauza/ai-flow/internal/planner"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/server"
	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/workspace"
	"github.com/mauza/ai-flow/web"
)

// Set by -ldflags (see the Makefile); empty when unknown.
var (
	version   = "dev"
	commit    string
	buildTime string
)

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()})))
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch os.Args[1] {
	case "server":
		err = serverCmd(ctx, os.Args[2:])
	case "node":
		err = runner.Main(ctx)
	case "validate":
		err = validateCmd(os.Args[2:])
	case "plan":
		err = planCmd(ctx, os.Args[2:])
	case "flow-tools":
		// stdio MCP server an agent harness starts: flow_finish + granted MCP tools.
		var srv *mcp.Server
		if srv, err = runner.FlowToolsServer(); err == nil {
			err = srv.Run(ctx, &mcp.StdioTransport{})
		}
	case "mcp":
		err = mcpCmd(ctx, os.Args[2:])
	case "mcp-demo":
		listen := ":8090"
		if len(os.Args) > 2 {
			listen = os.Args[2]
		}
		slog.Info("demo MCP server", "listen", listen, "tools", "word_stats, time_now")
		err = http.ListenAndServe(listen, mcpdemo.Handler())
	case "version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: ai-flow server|node|flow-tools|mcp|validate|plan|mcp-demo|version [flags]")
}

func mcpCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	baseURL := fs.String("url", envOr("AI_FLOW_URL", "http://localhost:8080"), "ai-flow control-plane URL")
	token := fs.String("token", os.Getenv("AI_FLOW_TOKEN"), "optional bearer token (or set AI_FLOW_TOKEN)")
	allowSteer := fs.Bool("allow-steer", false, "enable steering/write tools (decide_gate, steer_run, resume_run, create_task, send_story_to_flow, start_retro)")
	actor := fs.String("actor", "mcp-cli", "actor name recorded on decisions and steering actions")
	if err := fs.Parse(args); err != nil {
		return err
	}
	b := mcpserver.NewHTTPBackend(*baseURL, *token)
	srv := mcpserver.NewServer(b, mcpserver.Options{AllowSteer: *allowSteer, Actor: *actor})
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func envOr(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}

func logLevel() slog.Level {
	if os.Getenv("AI_FLOW_DEBUG") != "" {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

func loadConfig(fs *flag.FlagSet, args []string) (*config.Config, error) {
	return loadConfigPaths(fs, args, func(paths ...string) (*config.Config, error) {
		return config.LoadWithEmbeddedCatalog(releasecatalog.YAML(), paths...)
	})
}

func loadConfigPaths(fs *flag.FlagSet, args []string, load func(...string) (*config.Config, error)) (*config.Config, error) {
	var paths multiFlag
	fs.Var(&paths, "config", "config directory or file (repeatable; later files override)")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		if env := os.Getenv("AI_FLOW_CONFIG"); env != "" {
			paths = strings.Split(env, ",")
		} else {
			paths = []string{"deploy/config"}
		}
	}
	return load(paths...)
}

func serverCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	local := fs.Bool("local", false, "run nodes as local processes instead of Kubernetes Jobs")
	cfg, err := loadConfig(fs, args)
	if err != nil {
		return err
	}
	if *local {
		cfg.Env.Runs.Local = true
	}
	if err := os.MkdirAll(cfg.Env.Server.DataDir, 0o755); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.Env.Server.DataDir, "ai-flow.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	// The catalog and projects come from the database from now on; the
	// environment still comes from the files.
	cfg, stored, err := app.LoadStoredConfig(ctx, st, cfg)
	if err != nil {
		return err
	}
	switch {
	case stored.Seeded:
		slog.Info("catalog and projects seeded into the database; edit them in Settings")
	case stored.Error != "":
		slog.Error("config files", "err", stored.Error)
	case len(stored.FromFiles) > 0:
		slog.Info("took catalog or project changes since the last start", "entries", stored.FromFiles)
	}
	if len(stored.Protected) > 0 {
		slog.Info("preserved DB-applied improvement proposals over config file changes (export via /api/improvement/export-catalog)", "entries", stored.Protected)
	}
	env := &cfg.Env
	go st.Backups(ctx, filepath.Join(env.Server.DataDir, "backups"), 14)
	signer, err := grant.LoadOrCreate(env.Server.DataDir)
	if err != nil {
		return err
	}
	obj, err := objstore.New(ctx, env.ObjectStore, env.Server.DataDir)
	if err != nil {
		return err
	}
	h := hub.New()
	gh := github.New(env.GitHub.APIURL, config.Secret(env.GitHub.TokenEnv))

	var launch engine.Launcher
	var pods broker.PodIdentifier
	var refresh func(ctx context.Context, namespace, app string) error
	if env.Runs.Local {
		podURL := "http://127.0.0.1" + portOf(env.Server.PodListen)
		env.Server.PodURL = podURL
		launch = launcher.NewLocal(podURL, env.Server.DataDir, signer)
		slog.Info("local mode: nodes run as child processes (no isolation)")
	} else {
		cs, err := launcher.Client()
		if err != nil {
			return err
		}
		k := launcher.NewKube(cs, env)
		k.Version = version
		launch, pods = k, k
		refresh = k.RefreshArgoApp
	}

	eng := engine.New(cfg, st, launch, h, gh)
	if refresh != nil {
		eng.SetArgoRefresher(refresh)
	}
	if n := notify.New(env.Notify); n != nil {
		eng.SetNotifier(n)
		digest := ""
		if env.Notify.Digest != nil {
			digest = env.Notify.Digest.At + " " + env.Notify.Digest.TZ
		}
		slog.Info("notifications on", "ntfy", env.Notify.Ntfy.URL, "topic", env.Notify.Ntfy.Topic, "events", env.Notify.Events, "digest", strings.TrimSpace(digest))
	}
	qt := quota.New(cfg, st)
	eng.SetUpstreamUnavailable(qt.Unavailable)
	llmc := llm.New(cfg)
	llmc.OnUsage = func(ctx context.Context, model string, in, out, cached int64) {
		if err := st.RecordLLMUsage(context.WithoutCancel(ctx), model, in, out, cached, "control-plane"); err != nil {
			slog.Warn("record control-plane llm usage", "model", model, "err", err)
		}
	}
	llmc.OnLimit = qt.RecordLimitHit
	llmc.OnQuota = qt.RecordQuotaExhausted
	if err := qt.SetStateStore(ctx, st); err != nil {
		return fmt.Errorf("load quota state: %w", err)
	}
	pl := planner.New(cfg, llmc, gh)
	pl.SetQuotaSummary(qt.PlannerSummary)
	pl.SetUpstreamUnavailable(qt.Unavailable)
	agyModels := antigravity.NewModelCache()
	pl.SetModelSelections(agyModels)
	eng.SetModelSelections(agyModels)
	refreshAgyModels := func(rctx context.Context) {
		cur := cfg.Current()
		var probes []antigravity.UpstreamProbe
		configured := map[string][]string{}
		for name, up := range cur.Env.LLM.Upstreams {
			if up.IsAntigravity() {
				probes = append(probes, antigravity.UpstreamProbe{Name: name, Binary: up.Binary, AuthEnv: up.AuthEnv, AuthFile: up.AuthFile})
			}
		}
		if len(probes) == 0 {
			return
		}
		for _, m := range cur.Catalog.Models {
			if cur.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
				configured[m.Upstream] = append(configured[m.Upstream], m.Model)
			}
		}
		agyModels.Refresh(rctx, probes, configured)
	}
	pl.SetModelUnavailable(func(name string) (string, bool) {
		cur := cfg.Current()
		m := cur.Catalog.Models[name]
		if m == nil || !cur.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
			return "", false
		}
		return agyModels.Unavailable(m.Upstream, m.Model)
	})
	go func() {
		refreshAgyModels(ctx)
		t := time.NewTicker(30 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				refreshAgyModels(ctx)
			}
		}
	}()
	a := &app.App{Cfg: cfg, Store: st, Engine: eng, Planner: pl, Hub: h, LLM: llmc, GitHub: gh, Obj: obj, Quota: qt,
		Workspaces: workspace.New(filepath.Join(env.Server.DataDir, "workspaces"), gh, store.Now)}
	if n := notify.New(env.Notify); n != nil {
		a.Notifier = n
	}
	eng.SetTaskCreator(a.CreateTaskFromFlow)
	eng.SetNorthStar(a.NorthStar)
	pl.SetNorthStar(a.NorthStar)
	eng.OnRunDone(a.OnRunFinished)
	br := broker.New(cfg, st, eng, signer, obj, h, pods, mcpx.NewPool(env.MCP.Servers))
	br.SetLimitHook(qt.RecordLimitHit)
	br.SetQuotaHook(qt.RecordQuotaExhausted)
	br.SetVisitQuotaHook(qt.RecordVisitQuotaReport)

	ui, err := server.New(a, obj, web.FS())
	if err != nil {
		return err
	}
	ui.Build = server.BuildInfo{Version: version, Commit: commit, BuildTime: buildTime}
	var lin *intake.Linear
	if env.Linear.Enabled {
		if lin, err = intake.NewLinear(cfg, a); err != nil {
			slog.Warn("Linear intake disabled", "err", err)
			env.Linear.Enabled = false
			lin = nil
		}
	}
	if lin != nil {
		eng.SetHooks(lin)
		a.AddNotifier(lin)
		if env.Linear.Mode == "webhook" {
			h, err := lin.WebhookHandler()
			if err != nil {
				return err
			}
			ui.Mount("POST /webhooks/linear", h)
		}
		go lin.Run(ctx)
	}

	apiSrv := &http.Server{Addr: env.Server.Listen, Handler: logRequests(ui.Handler())}
	podSrv := &http.Server{Addr: env.Server.PodListen, Handler: br.Handler()}
	podListener, err := net.Listen("tcp", podSrv.Addr)
	if err != nil {
		return fmt.Errorf("broker listener: %w", err)
	}
	defer podListener.Close()
	var brokerReady atomic.Bool
	brokerReady.Store(true)
	ui.SetBrokerReady(brokerReady.Load)
	errc := make(chan error, 2)
	go func() { errc <- apiSrv.ListenAndServe() }()
	go func() {
		err := podSrv.Serve(podListener)
		brokerReady.Store(false)
		errc <- err
	}()
	go eng.Loop(ctx)
	go qt.Run(ctx)
	go a.RunImprovementLoop(ctx)
	go a.RunScheduleLoop(ctx)
	slog.Info("ai-flow started", "version", version, "ui", env.Server.Listen, "pods", env.Server.PodListen, "runs", ternary(env.Runs.Local, "local", env.Runs.Namespace))

	var serveErr error
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
		}
	}
	brokerReady.Store(false)
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	apiSrv.Shutdown(shutdown)
	podSrv.Shutdown(shutdown)
	return serveErr
}

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i:]
	}
	return ":" + listen
}

func ternary(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/events" {
			slog.Debug("api", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start))
		}
	})
}

func validateCmd(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	cfg, err := loadConfigPaths(fs, args, config.Load)
	if err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: ai-flow validate -config dir flow.yaml [flow.yaml...]")
	}
	bad := false
	for _, path := range fs.Args() {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := flow.Parse(data)
		if err != nil {
			fmt.Printf("%s: %v\n", path, err)
			bad = true
			continue
		}
		issues := resolve.Validate(resolve.Resolve(f, cfg), cfg)
		if len(issues) == 0 {
			fmt.Printf("%s: ok\n", path)
		}
		for _, i := range issues {
			fmt.Printf("%s: %s\n", path, i)
		}
		bad = bad || resolve.HasErrors(issues)
	}
	if bad {
		return fmt.Errorf("validation failed")
	}
	return nil
}

func planCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	project := fs.String("project", "", "project name")
	title := fs.String("title", "", "task title")
	body := fs.String("body", "", "task body")
	name := fs.String("name", "cli-plan", "flow name")
	cfg, err := loadConfigPaths(fs, args, config.Load)
	if err != nil {
		return err
	}
	gh := github.New(cfg.Env.GitHub.APIURL, config.Secret(cfg.Env.GitHub.TokenEnv))
	p := planner.New(cfg, llm.New(cfg), gh)
	start := time.Now()
	res, err := p.Plan(ctx, planner.Request{FlowName: *name, Project: *project, Title: *title, Body: *body})
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "# attempts=%d valid=%v took=%s\n# %s\n", res.Attempts, res.Valid, time.Since(start).Round(time.Second), res.Explanation)
	for _, i := range res.Issues {
		fmt.Fprintf(os.Stderr, "# %s\n", i)
	}
	fmt.Println(res.YAML)
	return nil
}
