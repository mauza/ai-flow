package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/llm"
	"github.com/mauza/ai-flow/internal/planner"
	"github.com/mauza/ai-flow/internal/protocol"
	"github.com/mauza/ai-flow/internal/runner"
	"github.com/mauza/ai-flow/internal/store"
)

func TestScheduledAuditLimitWiring(t *testing.T) {
	const (
		project      = "sandbox"
		schedule     = "daily-audit"
		audit        = "sweep_audit"
		inputPerCall = 256
	)
	for _, tc := range []struct {
		name                  string
		calls, input, allowed int
		rejection             string
	}{
		{"model_calls", 3, 4096, 3, "model-call limit 3 reached"},
		// Each small request fits on its own; two completed replies spend 512 tokens.
		{"input_tokens", 10, 512, 2, "input-token limit 512 reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			cfg, err := config.Load("../../deploy/config")
			must(err)
			cfg.Env.Metrics.URL = ""
			cfg.Projects[project].Spec.Repo = ""
			cfg.Projects[project].Spec.Schedules = []config.ProjectSchedule{{
				Name: schedule, Every: flow.Duration{Duration: 24 * time.Hour}, AutoStart: true,
				Task: &config.ScheduleTask{Title: "Audit fleet failures", Body: "Use template/continuous-audit."},
			}}
			limits := cfg.Catalog.Templates["continuous-audit"].Nodes["audit"].LLM.Limits
			limits.ModelCalls, limits.InputTokens = &tc.calls, &tc.input
			cfg.Catalog.Planner.Stream, cfg.Catalog.Planner.MaxAttempts = false, 1
			auditModel := cfg.Catalog.Planner.Model
			draft := fmt.Sprintf("```yaml\n"+`apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: audit, project: sandbox, start: manual}
spec:
  start: sweep
  nodes:
    sweep:
      uses: template/continuous-audit
      model: %s
      next: {created: $success, clean: $success}
`+"```", auditModel)

			var auditCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST /planner/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				writeScheduledAuditReply(w, draft, 1)
			})
			mux.HandleFunc("POST /audit/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
				call := int(auditCalls.Add(1))
				if call > tc.allowed {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"type":"fixture_script_exhausted"}}`)
					return
				}
				writeScheduledAuditReply(w, fmt.Sprintf("audit reply %d", call), inputPerCall)
			})

			st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
			must(err)
			t.Cleanup(func() { must(st.Close()) })
			h, launch := hub.New(), &scheduledAuditLauncher{}
			e := engine.New(cfg, st, launch, h, nil)
			a := &App{Cfg: cfg, Store: st, Engine: e, Hub: h}
			// PlanTask owns a background context. Drain it before closing the store,
			// even if an assertion fails; the fake server is closed first on cleanup.
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := waitForScheduledAuditPlanning(cleanup, a); err != nil {
					t.Errorf("planner cleanup: %v", err)
				}
			})
			fake := httptest.NewUnstartedServer(mux)
			fake.Config.ReadTimeout, fake.Config.WriteTimeout = 2*time.Second, 2*time.Second
			fake.Start()
			t.Cleanup(func() {
				fake.CloseClientConnections()
				fake.Close()
			})
			for name := range cfg.Env.LLM.Upstreams {
				cfg.Env.LLM.Upstreams[name] = config.Upstream{BaseURL: fake.URL + "/audit"}
			}
			cfg.Env.LLM.Upstreams["fixture-planner"] = config.Upstream{BaseURL: fake.URL + "/planner"}
			// Keep the planner and audit on distinct endpoints, even when they use the same catalog model.
			model := *cfg.Catalog.Models[auditModel]
			model.Upstream = "fixture-planner"
			cfg.Catalog.Models["fixture-planner"] = &model
			cfg.Catalog.Planner.Model = "fixture-planner"
			a.Planner = planner.New(cfg, llm.New(cfg), nil)

			signer := grant.New([]byte("test-signing-key"))
			pod := httptest.NewServer(broker.New(cfg, st, e, signer, nil, h, nil, nil).Handler())
			t.Cleanup(func() {
				pod.CloseClientConnections()
				pod.Close()
			})
			cfg.Env.Server.PodURL = pod.URL

			a.tickSchedules(ctx)
			s := a.loadScheduleState(ctx, project, schedule)
			if s.LastStatus != "started" || s.LastTaskID == "" {
				t.Fatalf("due schedule did not create a task: %+v", s)
			}
			must(waitForScheduledAuditPlanning(ctx, a))
			task, err := st.GetTask(ctx, s.LastTaskID)
			must(err)
			if task.Source != "schedule" || task.Project != project || !strings.HasPrefix(task.Identifier, schedule+"-") {
				t.Fatalf("missing scheduled provenance: %+v", task)
			}
			runs, err := st.ListRuns(ctx, store.RunFilter{TaskID: task.ID})
			must(err)
			if len(runs) != 1 || runs[0].FlowName != task.FlowName || runs[0].Project != project {
				t.Fatalf("want one auto-started run of the planned flow %q; got %d runs (task status %s: %s)", task.FlowName, len(runs), task.Status, task.Error)
			}
			run := runs[0]
			fv, err := st.GetFlow(ctx, run.FlowName, run.FlowVersion)
			must(err)
			if fv.TaskID != task.ID || fv.CreatedBy != "planner" {
				t.Fatalf("run did not use the planner's saved flow for %s: %+v", task.ID, fv)
			}
			res, err := e.Resolved(ctx, run)
			must(err)
			if ref := res.Flow.Metadata.Task; ref == nil || ref.Source != "schedule" || ref.ID != task.Identifier {
				t.Fatalf("resolved flow lost the planner's scheduled task reference: %+v", ref)
			}
			if n := res.Nodes[audit]; n == nil || n.Preset != "codebase-audit" || n.Type != flow.TypeAgent {
				t.Fatalf("expected resolved %s codebase-audit agent, got %+v", audit, n)
			}
			for range 3 {
				e.Tick(ctx)
			}
			v, err := st.LastVisit(ctx, run.ID)
			must(err)
			if v == nil || v.Node != audit || v.LaunchState != "launched" || launch.spec.RunID != run.ID || launch.spec.Node != audit || launch.spec.Seq != v.Seq {
				t.Fatalf("expected launched audit visit for %s, got visit %+v and launch %+v", run.ID, v, launch.spec)
			}

			// Stand in for the pod and its agent, but exchange the real launch grant
			// and feed the broker's bundle unmodified to the runner's dispatch shim.
			token, err := signer.Mint(grant.Claims{Kind: "launch", Run: run.ID, Seq: v.Seq, Node: audit}, time.Minute)
			must(err)
			var bundle protocol.Bundle
			status := postScheduledAuditJSON(t, ctx, pod.URL+"/v1/exchange", token, nil, &bundle)
			if status != http.StatusOK || bundle.RunID != run.ID || bundle.Seq != v.Seq || bundle.Node != audit || bundle.LLM == nil {
				t.Fatalf("expected broker bundle for %s/%s visit %d, got HTTP %d for %s/%s visit %d (LLM present: %t)", run.ID, audit, v.Seq, status, bundle.RunID, bundle.Node, bundle.Seq, bundle.LLM != nil)
			}
			shim := runner.NewShim(bundle.LLM, bundle.Grant)
			url, err := shim.Start()
			must(err)
			t.Cleanup(shim.Close)
			const payload = `{"messages":[{"role":"user","content":"Continue the audit"}]}`
			for call := 1; call <= tc.allowed+1; call++ {
				var reply struct {
					Choices []struct{ Message struct{ Content string } }
					Error   struct{ Type, Message string }
				}
				status := postScheduledAuditJSON(t, ctx, url+"/chat/completions", "", strings.NewReader(payload), &reply)
				if call <= tc.allowed {
					if status != http.StatusOK || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != fmt.Sprintf("audit reply %d", call) {
						t.Fatalf("call %d: want successful scripted reply, got HTTP %d %+v", call, status, reply)
					}
				} else if status != http.StatusTooManyRequests || reply.Error.Type != flow.LimitBudgetExceeded || reply.Error.Message != tc.rejection {
					t.Errorf("call %d: want typed %s rejection %q, got HTTP %d %+v", call, flow.LimitBudgetExceeded, tc.rejection, status, reply)
				}
			}
			if got := int(auditCalls.Load()); got != tc.allowed {
				t.Errorf("fake provider received %d audit requests, want exactly %d", got, tc.allowed)
			}
			t.Logf("%s: %d provider requests after %d attempts (ceiling: %s)", audit, auditCalls.Load(), tc.allowed+1, tc.rejection)
		})
	}
}

func writeScheduledAuditReply(w http.ResponseWriter, content string, input int) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":%d,"completion_tokens":1}}`, content, input)
}

func postScheduledAuditJSON(t *testing.T, ctx context.Context, url, token string, body io.Reader, out any) int {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatalf("POST %s: HTTP %d: %v", url, resp.StatusCode, err)
	}
	return resp.StatusCode
}

func waitForScheduledAuditPlanning(ctx context.Context, a *App) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		busy := false
		a.planning.Range(func(_, _ any) bool { busy = true; return false })
		if !busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

type scheduledAuditLauncher struct{ spec engine.LaunchSpec }

func (l *scheduledAuditLauncher) Launch(_ context.Context, spec engine.LaunchSpec) (string, error) {
	l.spec = spec
	return engine.JobName(spec), nil
}

func (*scheduledAuditLauncher) Status(context.Context, string) (engine.JobStatus, error) {
	return engine.JobStatus{State: engine.JobRunning}, nil
}

func (*scheduledAuditLauncher) Kill(context.Context, string) error { return nil }
