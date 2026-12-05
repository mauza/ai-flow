package server

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/store"
)

func TestMetricsScrapeContract(t *testing.T) {
	s, name := metricRelease(t)
	s.app.Cfg.Current().Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{
		Name: "periodic", Every: flow.Duration{Duration: time.Hour}, Flow: name,
	}}
	r := metricRun(t, s, name, "")
	metricOK(t, s.app.Store.SetRunState(t.Context(), r, store.RunFailed, "", store.Now()))
	m := getScrape(t, s.Handler())
	if m == nil {
		return
	}
	want := map[string]struct {
		typ    string
		labels []string // sorted by label name
	}{
		"ai_flow_finished_runs_total":                   {"counter", []string{"cause", "outcome", "project"}},
		"ai_flow_runs":                                  {"gauge", []string{"outcome", "project"}},
		"ai_flow_scheduler_heartbeat_timestamp_seconds": {"gauge", nil},
		"ai_flow_visits_started_total":                  {"counter", []string{"project"}},
		"ai_flow_visits_finished_total":                 {"counter", []string{"project"}},
		"ai_flow_runnable_queued_runs":                  {"gauge", []string{"project"}},
		"ai_flow_merged_releases_total":                 {"counter", []string{"project"}},
		"ai_flow_rollbacks_total":                       {"counter", []string{"project"}},
		"ai_flow_verified_restorations_total":           {"counter", []string{"project"}},
		"ai_flow_source_reverts_total":                  {"counter", []string{"project"}},
		"ai_flow_verified_shipments_total":              {"counter", []string{"project"}},
		"ai_flow_shipped_changes_7d":                    {"gauge", []string{"project"}},
		"ai_flow_run_tokens_total":                      {"counter", []string{"project"}},
		"ai_flow_run_uncached_tokens_total":             {"counter", []string{"project"}},
		"ai_flow_schedule_limit_skip_seconds":           {"gauge", []string{"project", "schedule"}},
	}
	for name, contract := range want {
		if got := m.types[name]; got != contract.typ {
			t.Errorf("%s TYPE = %q, want %q", name, got, contract.typ)
		}
		if len(m.samples[name]) == 0 && name != schedulerHeartbeat {
			t.Errorf("%s: expected at least one sample", name)
		}
		for _, sample := range m.samples[name] {
			if got := slices.Sorted(maps.Keys(sample.labels)); !slices.Equal(got, contract.labels) {
				t.Errorf("%s label keys = %v, want %v", name, got, contract.labels)
			}
		}
	}
	for name := range m.types {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected TYPE for %s", name)
		}
	}
	for name := range m.samples {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected sample for %s", name)
		}
	}
}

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

func TestMetricsCumulativeSuccessor(t *testing.T) {
	for _, tc := range []struct {
		name, parent, reverts string
		want                  float64
	}{
		{name: "recorded parent", parent: "aaa1111", want: 2},
		{name: "missing parent", want: 1},
		{name: "unrelated parent", parent: "ccc3333", want: 1},
		{name: "linked revert", parent: "aaa1111", reverts: "aaa1111", want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, name := metricRelease(t)
				first := metricRun(t, s, name, metricCard(t, s))
				metricVisit(t, s, first, "ship", "action", "merged", "", `{"number":7,"sha":"aaa1111"}`)
				metricVisit(t, s, first, "live", "action", "deployed", "", `{"version":"aaa1111"}`)
				metricVisit(t, s, first, "soak", "action", "healthy", "", `{"polls":3}`)
				getScrape(t, s.Handler()).want(t, shipped, "gauge", projectSample(1))
				time.Sleep(time.Hour)
				secondFlow := metricFlow(t, s, "successor-release", metricReleaseSpec)
				second := metricRun(t, s, secondFlow, "")
				outputs := fmt.Sprintf(`{"number":8,"sha":"bbb2222","previous_sha":%q,"reverts_sha":%q}`, tc.parent, tc.reverts)
				metricVisit(t, s, second, "ship", "action", "merged", "", outputs)
				metricVisit(t, s, second, "live", "action", "deployed", "", `{"version":"bbb2222"}`)
				getScrape(t, s.Handler()).want(t, shipped, "gauge", projectSample(0))
				metricVisit(t, s, second, "soak", "action", "healthy", "", `{"polls":3}`)
				getScrape(t, s.Handler()).want(t, shipped, "gauge", projectSample(tc.want))
				metricOK(t, s.app.Store.SetRunState(t.Context(), second, store.RunSucceeded, "", store.Now()))
				_, err := s.app.DeleteFlow(t.Context(), secondFlow)
				metricOK(t, err)
				getScrape(t, metricRestart(t, s).Handler()).want(t, shipped, "gauge", projectSample(tc.want))
			})
		})
	}
}

func TestMetricsReleaseCountersSurviveFlowDeletion(t *testing.T) {
	s, name := metricRelease(t)
	other := metricFlow(t, s, "other-release", metricReleaseSpec)
	ctx := t.Context()
	for _, flowName := range []string{name, other} {
		r := metricRun(t, s, flowName, "")
		metricVisit(t, s, r, "ship", "action", "merged", "", `{"number":7,"sha":"aaa1111"}`)
		if flowName == name {
			metricVisit(t, s, r, "live", "action", "deployed", "", `{"version":"aaa1111"}`)
			metricVisit(t, s, r, "soak", "action", "healthy", "", `{"polls":3}`)
			metricVisit(t, s, r, "back", "action", "rolled_back", "", `{"workflow_run_id":42}`)
			metricVisit(t, s, r, "restored", "action", "deployed", "", `{"restored_baseline":true}`)
			metricVisit(t, s, r, "revert_merge", "action", "merged", "", `{"number":8,"sha":"bbb2222","reverts_sha":"aaa1111"}`)
		}
		metricOK(t, s.app.Store.SetRunState(ctx, r, store.RunSucceeded, "", store.Now()))
	}
	checkCounters := func() {
		m := getScrape(t, s.Handler())
		m.want(t, merged, "counter", projectSample(2))
		for _, family := range []string{rolledBack, reverted, "ai_flow_verified_restorations_total", "ai_flow_verified_shipments_total"} {
			m.want(t, family, "counter", projectSample(1))
		}
	}
	checkCounters()
	for _, flowName := range []string{name, other} {
		if rec := do(s.Handler(), "DELETE", "/api/flows/"+flowName, nil); rec.Code != 200 {
			t.Fatalf("delete: %d %s", rec.Code, rec.Body)
		}
		s = metricRestart(t, s)
		checkCounters()
	}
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
