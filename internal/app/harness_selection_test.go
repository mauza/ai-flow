package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/antigravity"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/llm"
	"github.com/mauza/ai-flow/internal/planner"
	"github.com/mauza/ai-flow/internal/store"
)

// Run the fake CLI only if dispatch reaches the launcher. Report the failed
// job so it cannot occupy the schedule's slot and mask a later attempt.
type selectionLauncher struct {
	*quotaRecordingLauncher
	result engine.JobStatus
}

func (l *selectionLauncher) Launch(ctx context.Context, spec engine.LaunchSpec) (string, error) {
	job, err := l.quotaRecordingLauncher.Launch(ctx, spec)
	if err != nil {
		return "", err
	}
	cfg := l.app.Cfg.Current()
	m := cfg.Catalog.Models[l.launches[len(l.launches)-1].model]
	up := cfg.Env.LLM.Upstreams[m.Upstream]
	_, err = antigravity.Complete(ctx, antigravity.CompleteRequest{
		Binary: up.Binary, Model: m.Model, AuthEnv: up.AuthEnv,
		Messages: []antigravity.Message{{Role: "user", Content: "Review the result."}},
	})
	if err == nil {
		l.result = engine.JobStatus{State: engine.JobRunning}
		return job, nil
	}
	if agyErr, ok := errors.AsType[*antigravity.Error](err); !ok || !agyErr.BadRequest {
		return "", fmt.Errorf("fake model should reject the selection: %v", err)
	}
	l.result = engine.JobStatus{State: engine.JobFailed, Message: err.Error()}
	return job, nil
}

func (l *selectionLauncher) Status(context.Context, string) (engine.JobStatus, error) {
	return l.result, nil
}

func TestScheduledFlowRejectsUnsupportedHarnessSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			retired  = "gemini-3.8-flash-low"
			offered  = "gemini-4-neon-high"
			upstream = "antigravity"
			name     = "harness-audit"
		)
		ctx := t.Context()
		a, recording := newQuotaStartApp(t)
		l := &selectionLauncher{quotaRecordingLauncher: recording}
		a.Engine = engine.New(a.Cfg, a.Store, l, a.Hub, nil)
		a.Engine.OrphanGrace = 0
		a.Cfg.Env.Runs.MaxConcurrent = 1

		dir := t.TempDir()
		calls := filepath.Join(dir, "calls")
		binary := filepath.Join(dir, "agy")
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = models ]; then
  printf '%%s\n' '%s  Gemini 4 Neon (High)'
  exit 0
fi
printf '%%s\n' "$4" >> %q
if [ "$4" = '%s' ]; then
  printf 'invalid model selection: model %%s is not recognized as a known model\n' "$4" >&2
  exit 1
fi
printf '%%s\n' '{"status":"SUCCESS","response":"ok"}'
`, offered, calls, retired)
		if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TEST_SELECTION_AGY_AUTH", `{"token":"dummy"}`)
		up := config.Upstream{Type: config.UpstreamAntigravity, Binary: binary, AuthEnv: "TEST_SELECTION_AGY_AUTH"}
		a.Cfg.Env.LLM.Upstreams[upstream] = up
		for _, model := range []string{retired, offered} {
			a.Cfg.Catalog.Models[model] = &config.Model{Upstream: upstream, Model: model}
		}
		p := a.Cfg.Projects["sandbox"]
		p.Spec.Allow.Models = append(p.Spec.Allow.Models, retired, offered)
		p.Spec.Schedules = []config.ProjectSchedule{{
			Name: name, Flow: name, Every: flow.Duration{Duration: time.Hour}, Pacing: new(false),
		}}

		// Use the same discovery seam as the running server: a successful
		// model listing, with the availability check attached to the planner.
		cache := antigravity.NewModelCache()
		cache.Refresh(ctx, []antigravity.UpstreamProbe{{Name: upstream, Binary: binary, AuthEnv: up.AuthEnv}},
			map[string][]string{upstream: {retired, offered}})
		a.LLM = llm.New(a.Cfg)
		a.Planner = planner.New(a.Cfg, a.LLM, nil)
		a.Planner.SetModelUnavailable(func(name string) (string, bool) {
			cfg := a.Cfg.Current()
			m := cfg.Catalog.Models[name]
			if m == nil || !cfg.Env.LLM.Upstreams[m.Upstream].IsAntigravity() {
				return "", false
			}
			return cache.Unavailable(m.Upstream, m.Model)
		})
		if reason, out := cache.Unavailable(upstream, retired); !out || reason == "" {
			t.Fatal("fixture: successful agy listing must exclude the retired catalog model")
		}
		if reason, out := cache.Unavailable(upstream, offered); out {
			t.Fatalf("fixture: listed model must remain available: %s", reason)
		}

		// Represent a flow saved before the provider retired the slug.
		const src = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: harness-audit, project: sandbox}
spec:
  start: review
  nodes:
    review:
      type: agent
      model: gemini-3.8-flash-low
      prompt: Review the result.
      outcomes: [ok]
      next: {ok: $success}
`
		if _, err := a.Store.SaveFlow(ctx, &store.FlowVersion{Name: name, Project: "sandbox", YAML: src}); err != nil {
			t.Fatal(err)
		}

		// A run admitted before discovery must also be checked when it gets a slot.
		queued, err := a.Engine.CreateRun(ctx, name, 0, "")
		if err != nil {
			t.Fatal(err)
		}
		a.Engine.SetModelSelections(cache)
		if _, err := a.Engine.CreateRun(ctx, name, 0, ""); !errors.As(err, new(*engine.ModelSelectionError)) {
			t.Fatalf("manual start: want a model selection error, got %v", err)
		}
		a.Engine.Tick(ctx)
		rejected, err := a.Store.GetRun(ctx, queued.ID)
		if err != nil || rejected.Status != store.RunFailed || rejected.TerminalCause != "validation" || rejected.StartedAt != 0 {
			t.Fatalf("queued run should fail validation before starting: %+v, %v", rejected, err)
		}

		tick := func(when string) ScheduleState {
			t.Helper()
			a.tickSchedules(ctx)
			// Reconcile any fake job, including the no-result grace check.
			for range 3 {
				a.Engine.Tick(ctx)
			}
			st := a.loadScheduleState(ctx, "sandbox", name)
			if !strings.Contains(st.LastReason, "review") || !strings.Contains(st.LastReason, upstream) || !strings.Contains(st.LastReason, retired) {
				t.Errorf("%s: want schedule diagnostic naming review, %s and %s, got %q (%s)", when, upstream, retired, st.LastReason, st.LastStatus)
			}
			if st.LastStatus != "error" || !st.SelectionBlocked || st.RetryAt != 0 {
				t.Errorf("%s: want a configuration error without a timed retry, got %+v", when, st)
			}
			if st.LastRunID != "" {
				t.Errorf("%s: invalid selection queued run %s", when, st.LastRunID)
			}
			if len(l.launches) != 0 {
				t.Errorf("%s: got %d launch calls, want zero", when, len(l.launches))
			}
			raw, err := os.ReadFile(calls)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if n := strings.Count(string(raw), "\n"); n != 0 {
				t.Errorf("%s: got %d model calls (%q), want zero", when, n, strings.TrimSpace(string(raw)))
			}
			return st
		}
		first := tick("initial tick")
		time.Sleep(time.Hour) // Past both the transient retry delay and the normal interval.
		later := tick("later tick with unchanged configuration")
		if first != later {
			t.Errorf("later tick changed blocked schedule state: %+v -> %+v", first, later)
		}

		if _, _, err := a.SaveFlow(ctx, name, strings.Replace(src, retired, offered, 1), "test", ""); err != nil {
			t.Fatal(err)
		}
		a.tickSchedules(ctx)
		a.Engine.Tick(ctx)
		a.tickSchedules(ctx)
		st := a.loadScheduleState(ctx, "sandbox", name)
		if st.LastStatus != "started" || st.SelectionBlocked || st.LastRunID == "" || st.RetryAt != 0 {
			t.Fatalf("corrected selection did not start: %+v", st)
		}
		if len(l.launches) != 1 || l.launches[0].model != offered {
			t.Fatalf("want one launch on %q after correction, got %+v", offered, l.launches)
		}

		// A later discovery refresh affects new admissions, not an active job
		// or the run snapshot already pinned for it.
		active, err := a.Store.GetRun(ctx, st.LastRunID)
		if err != nil || active.Status != store.RunRunning || len(active.Snapshot) == 0 {
			t.Fatalf("want a running job with a pinned snapshot: %+v, %v", active, err)
		}
		if err := os.WriteFile(binary, []byte("#!/bin/sh\nprintf '%s\\n' 'another-model  Another Model'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		cache.Refresh(ctx, []antigravity.UpstreamProbe{{Name: upstream, Binary: binary, AuthEnv: up.AuthEnv}}, nil)
		if _, err := a.Engine.CreateRun(ctx, name, 0, ""); !errors.As(err, new(*engine.ModelSelectionError)) {
			t.Fatalf("new run after refresh: want a model selection error, got %v", err)
		}
		a.Engine.Tick(ctx)
		after, err := a.Store.GetRun(ctx, active.ID)
		if err != nil || after.Status != store.RunRunning || !bytes.Equal(after.Snapshot, active.Snapshot) || len(l.launches) != 1 {
			t.Fatalf("refresh disturbed the active run: %+v, launches=%v, err=%v", after, l.launches, err)
		}
	})
}
