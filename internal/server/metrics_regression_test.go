package server

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/store"
)

func TestMetricsDeduplicateMergeUsingAuthorityTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, name := metricRelease(t)
		h := s.Handler()
		for _, outputs := range []string{
			`{"number":7,"sha":"aaa1111","repository":"github.com/your-org/ai-flow-sandbox","base":"main","merged_at":1}`,
			`{"number":7,"sha":"aaa1111","repository":"GITHUB.COM/YOUR-ORG/AI-FLOW-SANDBOX","base":"main"}`,
		} {
			r := metricRun(t, s, name, "")
			metricVisit(t, s, r, "ship", "action", "merged", "", outputs)
			metricVisit(t, s, r, "live", "action", "deployed", "", `{"version":"aaa1111"}`)
			metricVisit(t, s, r, "soak", "action", "healthy", "", `{"polls":3}`)
			time.Sleep(time.Second)
		}
		m := getScrape(t, h)
		m.want(t, merged, "counter", projectSample(1))
		m.want(t, shipped, "gauge", projectSample(0))
		m.want(t, "ai_flow_verified_shipments_total", "counter", projectSample(1))
	})
}

func TestMetricsRepeatedFinishAndFlowDeletion(t *testing.T) {
	s := metricRestart(t, testServer(t, ""))
	name := metricFlow(t, s, "count-finish", `  start: decision
  nodes:
    decision: {type: gate, outcomes: [ok], next: {ok: $success}}
`)
	ctx := t.Context()
	r := metricRun(t, s, name, "")
	metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunFailed, "", store.Now()))
	metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunCanceled, "", store.Now()))
	_, err := s.app.Store.DeleteFlow(ctx, name)
	metricOK(t, err)
	getScrape(t, s.Handler()).want(t, finishedRuns, "counter", scrapeSample{map[string]string{"project": "sandbox", "outcome": "failed", "cause": "other"}, 1})
}

func TestMetricsScheduleForceAndPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := metricRestart(t, testServer(t, ""))
		name := metricFlow(t, s, "scheduled-gate", `  start: decision
  nodes:
    decision: {type: gate, outcomes: [ok], next: {ok: $success}}
`)
		s.app.Cfg.Current().Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{Name: "periodic", Every: flow.Duration{Duration: time.Hour}, Flow: name, MaxActiveRuns: 1}}
		ctx := t.Context()
		metricRun(t, s, name, "")
		trigger := func(force bool, want string) {
			st, err := s.app.TriggerSchedule(ctx, "sandbox", "periodic", force)
			metricOK(t, err)
			if st.LastStatus != want {
				t.Fatalf("status = %s, want %s", st.LastStatus, want)
			}
		}
		age := func(want float64) {
			getScrape(t, s.Handler()).want(t, limitSkip, "gauge", scrapeSample{map[string]string{"project": "sandbox", "schedule": "periodic"}, want})
		}
		trigger(false, "skipped")
		time.Sleep(time.Second)
		trigger(true, "started")
		age(1)
		metricOK(t, s.app.PauseSchedule(ctx, "sandbox", "periodic", true))
		time.Sleep(time.Second)
		metricOK(t, s.app.PauseSchedule(ctx, "sandbox", "periodic", false))
		trigger(false, "skipped")
		age(0)
	})
}
