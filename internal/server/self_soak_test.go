package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

const (
	schedulerHeartbeat = "ai_flow_scheduler_heartbeat_timestamp_seconds"
	visitsStarted      = "ai_flow_visits_started_total"
	visitsFinished     = "ai_flow_visits_finished_total"
)

func TestSelfSoakIdleSchedulerHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testServer(t, "")
		s.app.Cfg.Projects["sandbox"].Spec.Schedules = nil
		h := s.Handler()
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go s.app.RunScheduleLoop(ctx)
		synctest.Wait()

		for range 2 {
			time.Sleep(time.Minute)
			synctest.Wait()
			getScrape(t, h).want(t, schedulerHeartbeat, "gauge", scrapeSample{value: float64(time.Now().Unix()), labels: map[string]string{}})
		}
		lastTick := time.Now().Unix()
		stop()
		synctest.Wait()
		time.Sleep(5 * time.Minute)
		// Scraping a stalled scheduler must not refresh its heartbeat.
		getScrape(t, h).want(t, schedulerHeartbeat, "gauge", scrapeSample{value: float64(lastTick), labels: map[string]string{}})
	})
}

func TestSelfSoakVisitProgress(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	ctx := t.Context()
	h := s.Handler()
	assertProgress := func(starts, finishes float64) {
		t.Helper()
		scrape := getScrape(t, h)
		scrape.want(t, visitsStarted, "counter", projectSample(starts))
		scrape.want(t, visitsFinished, "counter", projectSample(finishes))
	}

	r := metricRun(t, s, metricFlow(t, s, "soak-progress", `  start: first
  nodes:
    first: {type: gate, outcomes: [ok], next: {ok: second}}
    second: {type: gate, outcomes: [ok], next: {ok: $success}}
`), "")

	getScrape(t, h).want(t, "ai_flow_runs", "gauge", scrapeSample{
		labels: map[string]string{"project": "sandbox", "outcome": "queued"}, value: 1,
	})
	assertProgress(0, 0) // A queued run has not started a visit.
	s.app.Engine.Tick(ctx)
	for i, node := range []string{"first", "second"} {
		v, err := s.app.Store.LastVisit(ctx, r.ID)
		metricOK(t, err)
		if v.Node != node || v.Status != store.VisitWaiting || v.StartedAt == 0 || v.FinishedAt != 0 {
			t.Fatalf("fixture: want a started, unfinished %s gate, got %+v", node, v)
		}
		s = metricRestart(t, s)
		h = s.Handler()
		s.app.Engine.Tick(ctx) // Recover the same waiting visit without replaying its start.
		assertProgress(float64(i+1), float64(i))
		metricOK(t, s.app.Engine.Decide(ctx, r.ID, v.Seq, "ok", "tester", ""))
		v, err = s.app.Store.GetVisit(ctx, r.ID, v.Seq)
		metricOK(t, err)
		if v.Status != store.VisitSucceeded || v.FinishedAt == 0 {
			t.Fatalf("fixture: want a finished %s gate, got %+v", node, v)
		}
		s.app.Engine.Tick(ctx)
	}
	assertProgress(2, 2)
	s.app.Engine.Tick(ctx)
	assertProgress(2, 2) // Polling terminal work does not count again.
	_, err := s.app.DeleteFlow(ctx, r.FlowName)
	metricOK(t, err)
	assertProgress(2, 2) // Removing visit history does not reset counters.
}

func TestSelfSoakRunnableQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := metricRestart(t, testServer(t, ""))
		cfg := s.app.Cfg.Current()
		cfg.Env.Runs.MaxConcurrent = 1
		s.app.Quota = quota.New(cfg, s.app.Store)
		s.app.Engine.SetUpstreamUnavailable(s.app.Quota.Unavailable)
		ctx := t.Context()
		assertRunnable := func(n float64) {
			t.Helper()
			getScrape(t, s.Handler()).want(t, "ai_flow_runnable_queued_runs", "gauge", projectSample(n))
		}
		gate := metricRun(t, s, metricFlow(t, s, "soak-gate", `  start: decide
  nodes:
    decide: {type: gate, outcomes: [ok], next: {ok: $success}}
`), "")
		assertRunnable(1)
		s.app.Engine.Tick(ctx)
		// The human wait occupies the only run slot.
		v, err := s.app.Store.LastVisit(ctx, gate.ID)
		metricOK(t, err)
		if v.Status != store.VisitWaiting {
			t.Fatalf("expected a waiting gate, got %s", v.Status)
		}
		assertRunnable(0)
		queued := metricRun(t, s, metricFlow(t, s, "soak-model", `  start: work
  nodes:
    work: {type: agent, model: TEST_MODEL, prompt: Work, outcomes: [done], next: {done: $success}}
`), "")
		assertRunnable(0)
		metricOK(t, s.app.Engine.Decide(ctx, gate.ID, v.Seq, "ok", "tester", ""))
		assertRunnable(1)
		upstream := cfg.Catalog.Models[cfg.Catalog.Planner.Model].Upstream
		s.app.Quota.RecordQuotaExhausted(upstream, time.Minute)
		assertRunnable(0) // Held even before the engine records the hold.
		s.app.Engine.Tick(ctx)
		r, err := s.app.Store.GetRun(ctx, queued.ID)
		metricOK(t, err)
		if r.Status != store.RunQueued || r.Error == "" {
			t.Fatalf("expected a queued quota hold, got %s: %q", r.Status, r.Error)
		}
		time.Sleep(time.Minute)
		assertRunnable(1) // Current quota wins over the last observed hold message.
	})
}
