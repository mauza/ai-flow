package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/hub"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/resolve"
	"github.com/mauza/ai-flow/internal/store"
)

const heldModel = "test-primary"
const heldUpstream = "test-primary-upstream"
const fallbackModel = "test-fallback"
const fallbackUpstream = "test-fallback-upstream"

const quotaFlow = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: quota-start, project: sandbox}
spec:
  start: ask
  nodes:
    ask:
      type: llm
      model: test-primary
      prompt: Check the result.
      outcomes: [ok]
      next: {ok: $success}
`

type quotaLaunch struct {
	model string
	held  bool
}

type quotaRecordingLauncher struct {
	launches []quotaLaunch
	app      *App
}

func (l *quotaRecordingLauncher) Launch(ctx context.Context, spec engine.LaunchSpec) (string, error) {
	// Count every invocation, even if inspecting the run fails.
	l.launches = append(l.launches, quotaLaunch{})
	// LaunchSpec has no model: the broker uses the run's resolved settings.
	run, err := l.app.Store.GetRun(ctx, spec.RunID)
	if err != nil {
		return "", err
	}
	res, err := l.app.Engine.Resolved(ctx, run)
	if err != nil {
		return "", err
	}
	model := res.Nodes[spec.Node].LLM.Model
	up := l.app.Cfg.Current().Catalog.Models[model].Upstream
	_, held := l.app.Quota.Unavailable(up)
	l.launches[len(l.launches)-1] = quotaLaunch{model: model, held: held}
	return engine.JobName(spec), nil
}

func (*quotaRecordingLauncher) Status(context.Context, string) (engine.JobStatus, error) {
	return engine.JobStatus{State: engine.JobRunning}, nil
}

func (*quotaRecordingLauncher) Kill(context.Context, string) error { return nil }

func newQuotaStartApp(t *testing.T) (*App, *quotaRecordingLauncher) {
	t.Helper()
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Catalog.Models[heldModel] = &config.Model{Upstream: heldUpstream, Model: heldModel}
	cfg.Catalog.Models[fallbackModel] = &config.Model{Upstream: fallbackUpstream, Model: fallbackModel}
	for _, up := range []string{heldUpstream, fallbackUpstream} {
		cfg.Env.LLM.Upstreams[up] = config.Upstream{Quota: &config.UpstreamQuota{TokensWeekly: 100_000}}
	}
	cfg.Env.LLM.Pacing = config.Pacing{}
	cfg.Catalog.Planner.Model = fallbackModel
	cfg.Projects["sandbox"].Spec.Allow.Models = []string{heldModel, fallbackModel}
	st, err := store.Open(filepath.Join(t.TempDir(), "quota-start.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	a := &App{Cfg: cfg, Store: st, Hub: hub.New(), Quota: quota.New(cfg, st)}
	l := &quotaRecordingLauncher{app: a}
	a.Engine = engine.New(cfg, st, l, a.Hub, nil)
	a.Engine.SetUpstreamUnavailable(a.Quota.Unavailable)
	return a, l
}

func saveQuotaFlow(t *testing.T, a *App, src string) *store.FlowVersion {
	t.Helper()
	fv, issues, err := a.SaveFlow(t.Context(), "quota-start", src, "test", "")
	if err != nil || resolve.HasErrors(issues) {
		t.Fatalf("precondition: save valid flow: %v, %v", err, issues)
	}
	return fv
}

func (l *quotaRecordingLauncher) assertNoExhaustedLaunch(t *testing.T) {
	t.Helper()
	for _, launch := range l.launches {
		if launch.held {
			t.Errorf("launcher invoked for exhausted model %q", launch.model)
		}
	}
}

func TestSavedStartAgainstExhaustedQuota(t *testing.T) {
	const fallback = `      llm:
        fallbacks: [test-fallback]
        on_limit:
          quota_exhausted: {action: fallback}
`
	for _, tc := range []struct {
		name, llm                 string
		useFallback, holdFallback bool
	}{
		{name: "declared_fallback", llm: fallback, useFallback: true},
		{name: "retry_then_fallback", llm: strings.Replace(fallback, "action: fallback", "action: retry, then: fallback", 1), useFallback: true},
		{name: "held_fallback", llm: fallback, holdFallback: true},
		{name: "fallback_not_enabled_for_quota", llm: strings.Replace(fallback, "quota_exhausted", "rate_limited", 1)},
		{name: "no_fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a, l := newQuotaStartApp(t)
			fv := saveQuotaFlow(t, a, quotaFlow+tc.llm)
			a.Quota.RecordQuotaExhausted(heldUpstream, time.Hour)
			if tc.holdFallback {
				a.Quota.RecordQuotaExhausted(fallbackUpstream, time.Hour)
			}

			_, err := a.Engine.CreateRun(ctx, fv.Name, fv.Version, "")
			a.Engine.Tick(ctx)
			l.assertNoExhaustedLaunch(t)
			if err != nil {
				if tc.useFallback {
					t.Errorf("want to start with available declared fallback, got %v", err)
				}
				for _, want := range []string{"node ask.model", heldModel, heldUpstream, "held until"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("want %q in repairable validation error, got %v", want, err)
					}
				}
				if tc.holdFallback && (!strings.Contains(err.Error(), fallbackModel) || !strings.Contains(err.Error(), fallbackUpstream)) {
					t.Errorf("want exhausted fallback model and upstream in error, got %v", err)
				}
				runs, listErr := a.Store.ListRuns(ctx, store.RunFilter{FlowName: fv.Name})
				if listErr != nil || len(runs) != 0 || len(l.launches) != 0 {
					t.Fatalf("rejected flow created %d runs and %d launches (list error: %v), want neither", len(runs), len(l.launches), listErr)
				}
			} else if !tc.useFallback {
				t.Error("CreateRun accepted an exhausted model with no usable fallback; want validation error before launch")
			} else if len(l.launches) != 1 || l.launches[0].model != fallbackModel {
				t.Errorf("accepted flow must launch only its declared fallback %q; got %+v", fallbackModel, l.launches)
			}
			saved, err := a.Store.GetFlow(ctx, fv.Name, 0)
			if err != nil || saved.Version != fv.Version || saved.YAML != fv.YAML {
				t.Fatalf("quota admission changed the saved flow: %+v, %v", saved, err)
			}
		})
	}
}

func TestQueuedStartRechecksQuota(t *testing.T) {
	for _, tc := range []struct{ name, llm string }{
		{name: "scheduled_hold"},
		{name: "declared_fallback", llm: `      llm:
        fallbacks: [test-fallback]
        on_limit:
          quota_exhausted: {action: fallback}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				a, l := newQuotaStartApp(t)
				a.Cfg.Env.Runs.MaxConcurrent = 1
				fv := saveQuotaFlow(t, a, quotaFlow+tc.llm)
				blocker, err := a.Engine.CreateRun(ctx, fv.Name, fv.Version, "")
				if err != nil {
					t.Fatal(err)
				}
				a.Engine.Tick(ctx)
				if len(l.launches) != 1 || l.launches[0] != (quotaLaunch{model: heldModel}) {
					t.Fatalf("precondition: blocker must occupy the slot: %+v", l.launches)
				}
				a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
					Name: "audit", Flow: fv.Name, Pacing: new(false), MaxActiveRuns: 2, Every: flow.Duration{Duration: time.Hour},
				}}
				st, err := a.TriggerSchedule(ctx, "sandbox", "audit", false)
				if err != nil || st.LastRunID == "" {
					t.Fatalf("precondition: schedule must queue a run: %+v, %v", st, err)
				}
				id := st.LastRunID
				assertQueued := func() *store.Run {
					t.Helper()
					r, err := a.Store.GetRun(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					if r.Status != store.RunQueued || r.StartedAt != 0 || len(l.launches) != 1 {
						t.Fatalf("want unstarted queued run, got status=%q started_at=%d launches=%+v", r.Status, r.StartedAt, l.launches)
					}
					return r
				}
				a.Engine.Tick(ctx)
				assertQueued()
				a.Quota.RecordQuotaExhausted(heldUpstream, time.Minute)
				if err := a.Engine.Cancel(ctx, blocker.ID); err != nil {
					t.Fatal(err)
				}
				a.Engine.Tick(ctx)
				want := fallbackModel
				if tc.llm == "" {
					if r := assertQueued(); !strings.Contains(r.Error, heldUpstream) {
						t.Errorf("want a visible quota hold, got %q", r.Error)
					}
					time.Sleep(time.Minute)
					want = heldModel
				}
				a.Engine.Tick(ctx)
				if len(l.launches) != 2 || l.launches[1] != (quotaLaunch{model: want}) {
					t.Fatalf("want one launch on %q after the slot opens and quota permits, got %+v", want, l.launches)
				}
				r, err := a.Store.GetRun(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if r.Status != store.RunRunning || r.Error != "" {
					t.Fatalf("want same run started without error, got status=%q error=%q", r.Status, r.Error)
				}
			})
		})
	}
}

func TestScheduledStartHoldsForResolvedModelQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		a, l := newQuotaStartApp(t)
		p := a.Cfg.Projects["sandbox"]
		p.Spec.Allow.Models = []string{heldModel} // Only the exhausted upstream can run this flow.
		p.Spec.Schedules = []config.ProjectSchedule{{
			Name: "audit", AutoStart: true, Every: flow.Duration{Duration: time.Hour},
			Task: &config.ScheduleTask{Title: "Audit"},
		}}
		fv := saveQuotaFlow(t, a, quotaFlow)
		// Seed a scheduled task at the point where planning has saved a valid flow.
		task := &store.Task{ID: "t-quota", Source: "schedule", Project: "sandbox", Title: "Audit", FlowName: fv.Name, Status: store.TaskFlowReady}
		if err := a.CreateTask(ctx, task, false); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.SetKV(ctx, kvTaskAutoStart(task.ID), (autoStart{Schedule: "audit"}).json()); err != nil {
			t.Fatal(err)
		}
		a.Quota.RecordQuotaExhausted(heldUpstream, time.Minute)
		if dec := a.Quota.ScheduleDecision(ctx, task.Project, 1); dec.PrimaryUpstream != fallbackUpstream || dec.Hold {
			t.Fatalf("precondition: project pacing must not hide the flow-specific hold, got %+v", dec)
		}
		start := func() {
			t.Helper()
			if err := a.startQueued(ctx, task.Project); err != nil {
				t.Fatal(err)
			}
			a.Engine.Tick(ctx)
		}
		state := func() (int, *store.Task) {
			t.Helper()
			runs, err := a.Store.ListRuns(ctx, store.RunFilter{TaskID: task.ID})
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.Store.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			return len(runs), got
		}

		start()
		if runs, got := state(); runs != 0 || got.Status != store.TaskFlowReady || got.Error != "" || len(l.launches) != 0 {
			t.Errorf("during quota hold: want flow_ready with no error, run, or launch; got status=%q error=%q runs=%d launches=%+v", got.Status, got.Error, runs, l.launches)
		}
		time.Sleep(time.Minute) // Advance the synctest clock to the upstream reset.
		if until, held := a.Quota.Unavailable(heldUpstream); held {
			t.Fatalf("precondition: quota did not reset at %s", until)
		}
		start()
		start() // Repeated admission must not restart the same task.
		if runs, got := state(); runs != 1 || got.Status != store.TaskRunning || got.Error != "" {
			t.Errorf("after quota recovery: want one running run with no task error; got status=%q error=%q runs=%d", got.Status, got.Error, runs)
		}
		if len(l.launches) != 1 || l.launches[0] != (quotaLaunch{model: heldModel}) {
			t.Errorf("want exactly one launch on %q after quota recovery; got %+v", heldModel, l.launches)
		}
		l.assertNoExhaustedLaunch(t)
	})
}

func TestScheduledStartDoesNotHoldInvalidFlow(t *testing.T) {
	ctx := t.Context()
	a, _ := newQuotaStartApp(t)
	a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{Name: "audit", AutoStart: true}}
	// Save while both models are authorized, then remove fallback permission.
	fv := saveQuotaFlow(t, a, quotaFlow+`      llm:
        fallbacks: [test-fallback]
        on_limit:
          quota_exhausted: {action: fallback}
`)
	a.Cfg.Projects["sandbox"].Spec.Allow.Models = []string{heldModel}
	a.Quota.RecordQuotaExhausted(heldUpstream, time.Hour)
	task := &store.Task{ID: "t-invalid", Source: "schedule", Project: "sandbox", Title: "Audit", FlowName: fv.Name, Status: store.TaskFlowReady}
	if err := a.CreateTask(ctx, task, false); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SetKV(ctx, kvTaskAutoStart(task.ID), (autoStart{Schedule: "audit"}).json()); err != nil {
		t.Fatal(err)
	}
	if err := a.startQueued(ctx, task.Project); err != nil {
		t.Fatal(err)
	}
	got, err := a.Store.GetTask(ctx, task.ID)
	if err != nil || got.Status != store.TaskPlanFailed || !strings.Contains(got.Error, "project does not allow model") {
		t.Fatalf("want the static validation error, got task %+v, error %v", got, err)
	}
}

func TestSavedFlowScheduleRetriesQuotaHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		a, l := newQuotaStartApp(t)
		fv := saveQuotaFlow(t, a, quotaFlow)
		a.Cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
			Name: "audit", Flow: fv.Name, Every: flow.Duration{Duration: time.Hour},
		}}
		a.Quota.RecordQuotaExhausted(heldUpstream, scheduleRetry)
		a.tickSchedules(ctx)
		st := a.loadScheduleState(ctx, "sandbox", "audit")
		if st.LastStatus != "skipped" || st.LastRunAt != 0 || st.LastRunID != "" || st.RetryAt == 0 || !strings.Contains(st.LastReason, heldUpstream) {
			t.Fatalf("want unconsumed schedule with quota retry, got %+v", st)
		}
		a.Engine.Tick(ctx)
		if len(l.launches) != 0 {
			t.Fatalf("started a run while quota was held: %+v", l.launches)
		}
		time.Sleep(scheduleRetry)
		a.tickSchedules(ctx)
		a.tickSchedules(ctx)
		a.Engine.Tick(ctx)
		if len(l.launches) != 1 || l.launches[0] != (quotaLaunch{model: heldModel}) {
			t.Fatalf("want one launch after the reset, got %+v", l.launches)
		}
	})
}
