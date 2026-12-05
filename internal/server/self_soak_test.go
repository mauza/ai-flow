package server

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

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
}
