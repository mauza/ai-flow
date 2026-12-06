package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/broker"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/grant"
	"github.com/mauza/ai-flow/internal/protocol"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

const (
	schedulerHeartbeat = "ai_flow_scheduler_heartbeat_timestamp_seconds"
	visitsStarted      = "ai_flow_visits_started_total"
	visitsFinished     = "ai_flow_visits_finished_total"
	dispatchableWork   = "ai_flow_dispatchable_work"
)

func TestMetricsSchedulerHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := metricRestart(t, testServer(t, ""))
		s.app.Cfg.Current().Projects["sandbox"].Spec.Schedules = nil
		h := s.Handler()
		check := func(want float64) {
			t.Helper()
			getScrape(t, h).want(t, schedulerHeartbeat, "gauge", scrapeSample{map[string]string{}, want})
		}
		check(0) // A scrape before the first tick is not evidence of liveness.
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.app.RunScheduleLoop(ctx)
		}()
		defer func() { cancel(); <-done }()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		first := float64(time.Now().Unix())
		check(first)
		time.Sleep(10 * time.Second)
		check(first) // Scraping between ticks must not refresh the timestamp.
		time.Sleep(50 * time.Second)
		synctest.Wait()
		check(float64(time.Now().Unix()))
	})
}

func TestMetricsProgressInitialization(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	s.app.Cfg.Current().Projects["another"] = &config.Project{}
	m := getScrape(t, s.Handler())
	for name, typ := range map[string]string{visitsStarted: "counter", visitsFinished: "counter", dispatchableWork: "gauge"} {
		m.want(t, name, typ, projectSample(0), scrapeSample{map[string]string{"project": "another"}, 0})
	}
}

func assertProgress(t *testing.T, s *Server, started, finished float64) {
	t.Helper()
	m := getScrape(t, s.Handler())
	m.want(t, visitsStarted, "counter", projectSample(started))
	m.want(t, visitsFinished, "counter", projectSample(finished))
}

func TestMetricsVisitBrokerLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, result, status string }{
		{"success", `{"outcome":"pass"}`, store.RunSucceeded},
		{"runner_error", `{"error":"runner failed"}`, store.RunFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := metricRestart(t, testServer(t, ""))
			name := metricFlow(t, s, "check", `  start: check
  nodes:
    check: {type: check, run: 'true', next: {pass: $success, fail: $fail}}
`)
			r := metricRun(t, s, name, "")
			// Seed the durable pending state before a worker exchanges its launch grant.
			v, err := s.app.Store.AddVisit(t.Context(), r.ID, "check", "check")
			metricOK(t, err)
			assertProgress(t, s, 0, 0)
			s = metricRestart(t, s)
			signer := grant.New([]byte("test-only-progress-metrics-key"))
			launch, err := signer.Mint(grant.Claims{Kind: "launch", Run: r.ID, Seq: v.Seq}, time.Minute)
			metricOK(t, err)
			h := broker.New(s.app.Cfg, s.app.Store, s.app.Engine, signer, nil, s.app.Hub, nil, nil).Handler()
			post := func(path, token, body string) []byte {
				t.Helper()
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: got HTTP %d: %s", path, w.Code, w.Body)
				}
				return w.Body.Bytes()
			}
			var bundle protocol.Bundle
			metricOK(t, json.Unmarshal(post("/v1/exchange", launch, ""), &bundle))
			assertProgress(t, s, 1, 0)
			post("/v1/exchange", launch, "") // A worker retry is not a second visit.
			assertProgress(t, s, 1, 0)
			for _, want := range []bool{true, false} {
				var result struct{ Accepted bool }
				metricOK(t, json.Unmarshal(post("/v1/result", bundle.Grant, tc.result), &result))
				if result.Accepted != want {
					t.Fatalf("result accepted = %t, want %t", result.Accepted, want)
				}
				assertProgress(t, s, 1, 1)
			}
			s = metricRestart(t, s)
			s.app.Engine.Tick(t.Context())
			assertMetricRunStatus(t, s, r.ID, tc.status)
			assertProgress(t, s, 1, 1)
		})
	}
}

const progressGate = `  start: gate
  nodes:
    gate: {type: gate, outcomes: [ok], next: {ok: $success}}
`

func assertMetricRunStatus(t *testing.T, s *Server, id, want string) *store.Run {
	t.Helper()
	r, err := s.app.Store.GetRun(t.Context(), id)
	metricOK(t, err)
	if r.Status != want {
		t.Fatalf("run %s: status = %q, want %q (error: %s)", id, r.Status, want, r.Error)
	}
	return r
}

func TestMetricsVisitRecoveryAndCancellation(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	ctx := t.Context()
	name := metricFlow(t, s, "approval", progressGate)
	r := metricRun(t, s, name, "")
	v, err := s.app.Store.AddVisit(ctx, r.ID, "gate", "gate")
	metricOK(t, err)
	assertProgress(t, s, 0, 0)
	s = metricRestart(t, s)
	s.app.Engine.Tick(ctx)
	assertMetricRunStatus(t, s, r.ID, store.RunWaiting)
	assertProgress(t, s, 1, 0)
	s = metricRestart(t, s)
	s.app.Engine.Tick(ctx)
	assertProgress(t, s, 1, 0)
	metricOK(t, s.app.Engine.Decide(ctx, r.ID, v.Seq, "ok", "test", ""))
	assertMetricRunStatus(t, s, r.ID, store.RunSucceeded)
	assertProgress(t, s, 1, 1)

	canceled := metricRun(t, s, name, "")
	_, err = s.app.Store.AddVisit(ctx, canceled.ID, "gate", "gate")
	metricOK(t, err)
	metricOK(t, s.app.Engine.Cancel(ctx, canceled.ID))
	assertMetricRunStatus(t, s, canceled.ID, store.RunCanceled)
	assertProgress(t, s, 1, 2) // Canceling a pending visit closes it but does not start it.
}

func TestMetricsVisitActionError(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	name := metricFlow(t, s, "propose", `  start: propose
  nodes:
    propose: {type: action, action: create_tasks, with: {items: '[]'}, next: {created: $success, none: $success}}
`)
	// This engine has no task creator. The action starts but deterministically fails.
	r := metricRun(t, s, name, "")
	s.app.Engine.Tick(t.Context())
	if got := assertMetricRunStatus(t, s, r.ID, store.RunFailed); !strings.Contains(got.Error, "task creator is not configured") {
		t.Fatalf("unexpected failure: %s", got.Error)
	}
	assertProgress(t, s, 1, 1)
}

type progressTransport func(*http.Request) (*http.Response, error)

func (f progressTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMetricsVisitWaitingAction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := metricRestart(t, testServer(t, ""))
		ctx := t.Context()
		s.app.Cfg.Current().Projects["sandbox"].Spec.Deploy = &config.Deploy{URL: "http://health.example.invalid"}
		polls := 0
		s.app.Engine.HTTP.Transport = progressTransport(func(*http.Request) (*http.Response, error) {
			polls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
		})
		name := metricFlow(t, s, "soak", `  start: soak
  nodes:
    soak: {type: action, action: check_health, with: {duration: 1m}, next: {healthy: $success, degraded: $fail, timeout: $fail}}
`)
		r := metricRun(t, s, name, "")
		for _, elapsed := range []time.Duration{0, 30 * time.Second} {
			time.Sleep(elapsed)
			s.app.Engine.Tick(ctx)
			assertMetricRunStatus(t, s, r.ID, store.RunRunning)
			assertProgress(t, s, 1, 0)
			getScrape(t, s.Handler()).want(t, dispatchableWork, "gauge", projectSample(0))
		}
		time.Sleep(30 * time.Second)
		s.app.Engine.Tick(ctx)
		assertMetricRunStatus(t, s, r.ID, store.RunSucceeded)
		if polls != 3 {
			t.Fatalf("health polls = %d, want 3", polls)
		}
		assertProgress(t, s, 1, 1)
	})
}

func TestMetricsDispatchableWorkAdmission(t *testing.T) {
	synctest.Test(t, testMetricsDispatchableWorkAdmission)
}

func testMetricsDispatchableWorkAdmission(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	ctx := t.Context()
	cfg := s.app.Cfg.Current()
	cfg.Env.Runs.MaxConcurrent = 1
	s.app.Quota = quota.New(s.app.Cfg, s.app.Store)
	s.app.Engine.SetUpstreamUnavailable(s.app.Quota.Unavailable)
	gate := metricFlow(t, s, "approval", progressGate)
	model := metricFlow(t, s, "ask", `  start: ask
  nodes:
    ask: {type: llm, model: TEST_MODEL, prompt: hello, outcomes: [done], next: {done: $success}}
`)
	check := func(want float64) {
		t.Helper()
		getScrape(t, s.Handler()).want(t, dispatchableWork, "gauge", projectSample(want))
	}
	blocker := metricRun(t, s, gate, "")
	check(1)
	s.app.Engine.Tick(ctx)
	assertMetricRunStatus(t, s, blocker.ID, store.RunWaiting)
	check(0) // A human gate is not work for the dispatcher.
	held := metricRun(t, s, model, "")
	s.app.Engine.Tick(ctx)
	assertMetricRunStatus(t, s, held.ID, store.RunQueued)
	check(0) // The waiting run still occupies the engine's only slot.
	getScrape(t, s.Handler()).want(t, "ai_flow_runs", "gauge",
		scrapeSample{map[string]string{"project": "sandbox", "outcome": "waiting"}, 1},
		scrapeSample{map[string]string{"project": "sandbox", "outcome": "queued"}, 1})

	upstream := cfg.Catalog.Models[cfg.Catalog.Planner.Model].Upstream
	s.app.Quota.RecordQuotaExhausted(upstream, time.Minute)
	metricOK(t, s.app.Engine.Cancel(ctx, blocker.ID))
	check(0) // Live quota can block admission before the engine writes a hold reason.
	ready := metricRun(t, s, gate, "")
	check(1) // A quota-held older run does not exclude eligible younger work.
	s.app.Engine.Tick(ctx)
	if got := assertMetricRunStatus(t, s, held.ID, store.RunQueued); !strings.Contains(got.Error, "quota hold") {
		t.Fatalf("expected quota hold, got %q", got.Error)
	}
	assertMetricRunStatus(t, s, ready.ID, store.RunWaiting)
	check(0)
	metricOK(t, s.app.Engine.Cancel(ctx, ready.ID))
	time.Sleep(time.Minute)
	check(1) // The old persisted hold reason must not mask recovered quota.
}
