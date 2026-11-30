package engine_test

import (
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/store"
)

// releaseWithOutage builds the release tail of a pipeline whose live step may
// declare the unreachable outcome. report and revert are comment_task stand-ins
// so the path shows which one a run reached.
func releaseWithOutage(live string) string {
	return `    ship:
      type: action
      action: merge_pull_request
      next: { merged: live, conflict: $fail, blocked: $fail, timeout: $fail }
` + live + `
    soak:
      type: action
      action: check_health
      with: { duration: 100ms }
      next: { healthy: $success, degraded: revert, timeout: report }
    revert:
      type: action
      action: comment_task
      with: { body: revert }
      next: { done: $fail }
    report:
      type: action
      action: comment_task
      with: { body: "production unreachable, release health unconfirmed, check production" }
      next: { done: $fail }
`
}

const liveUnreachable = `    live:
      type: action
      action: wait_for_deploy
      outcomes: [deployed, timeout, unreachable]
      next: { deployed: soak, timeout: revert, unreachable: report }`

const liveLegacy = `    live:
      type: action
      action: wait_for_deploy
      next: { deployed: soak, timeout: revert }`

// toLive ticks until the run is at its live step.
func toLive(h *harness, id string) {
	h.e.Tick(h.ctx)
	for i := 0; i < 6 && h.current(id).Node != "live"; i++ {
		h.e.Tick(h.ctx)
	}
}

// waitOutLive runs the flow to its live step and expires that step's wait.
func waitOutLive(t *testing.T, h *harness, id string) {
	t.Helper()
	toLive(h, id)
	h.e.Tick(h.ctx) // a first poll that does not finish
	v := h.current(id)
	if v.Node != "live" || v.Status != store.VisitRunning {
		t.Fatalf("live should be waiting: %+v (%s)", v, h.path(id))
	}
	if err := h.st.UpdateVisit(h.ctx, id, v.Seq, map[string]any{"started_at": store.Now() - 24*60*60*1000, "deadline": store.Now() - 1}); err != nil {
		t.Fatal(err)
	}
	h.e.Tick(h.ctx)
}

func outage(version string) *fakeWorld {
	return &fakeWorld{state: "clean", mergeable: true, version: version, metric: "0", appStatus: 200, noVersion: true,
		checks: []map[string]any{{"name": "t", "status": "completed", "conclusion": "success"}}}
}

func liveVisit(t *testing.T, h *harness, id string) *store.Visit {
	t.Helper()
	vs, _ := h.st.Visits(h.ctx, id)
	for _, v := range vs {
		if v.Node == "live" {
			return v
		}
	}
	t.Fatal("no live visit")
	return nil
}

// Production that never answers is not proof of a bad release: a flow that declares
// unreachable gets it, with the errors, and never reaches the revert.
func TestWaitForDeployUnreachableWhenNothingEverAnswers(t *testing.T) {
	h, id := releaseFlow(t, outage("oldsha0000000"), nil, releaseWithOutage(liveUnreachable))
	waitOutLive(t, h, id)
	v := liveVisit(t, h, id)
	if v.Outcome != "unreachable" || !strings.Contains(v.Summary, "version") || !strings.Contains(string(v.Outputs), "log_tail") {
		t.Fatalf("live: %s %q %s (%s)", v.Outcome, v.Summary, v.Outputs, h.path(id))
	}
	h.e.Tick(h.ctx)
	if got := h.path(id); strings.Contains(got, "revert") || !strings.Contains(got, "report:done") {
		t.Fatalf("path %s", got)
	}
	if r := h.run(id); r.Status != store.RunFailed || !strings.Contains(r.Error, "live#1 → unreachable") {
		t.Fatalf("the run's reason must be the outage: %s %q", r.Status, r.Error)
	}
}

// Still unreachable after the bounded re-probing: the report, not a revert,
// and the failure reason names the outage rather than the visit limit.
func TestUnreachableAfterBoundedProbingReports(t *testing.T) {
	h, id := releaseFlow(t, outage("oldsha0000000"), nil, releaseWithOutage(`    live:
      type: action
      action: wait_for_deploy
      outcomes: [deployed, timeout, unreachable]
      max_visits: 1
      on_exhausted: report
      next: { deployed: soak, timeout: revert, unreachable: live }`))
	waitOutLive(t, h, id)
	for i := 0; i < 3 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
	}
	r := h.run(id)
	if got := h.path(id); strings.Contains(got, "revert") || !strings.Contains(got, "report:done") {
		t.Fatalf("path %s", got)
	}
	if r.Status != store.RunFailed || !strings.Contains(r.Error, "live#1 → unreachable") {
		t.Fatalf("%s %q", r.Status, r.Error)
	}
}

// Without the outcome the node behaves as before: timeout.
func TestWaitForDeployUnreachableNeedsOptIn(t *testing.T) {
	h, id := releaseFlow(t, outage("oldsha0000000"), nil, releaseWithOutage(liveLegacy))
	waitOutLive(t, h, id)
	if v := liveVisit(t, h, id); v.Outcome != "timeout" {
		t.Fatalf("live: %s %q", v.Outcome, v.Summary)
	}
}

// An endpoint that answered with another commit, or unhealthy, is a timeout
// even when unreachable is declared.
func TestWaitForDeployAnsweringIsNotUnreachable(t *testing.T) {
	for name, tweak := range map[string]func(*fakeWorld){
		"wrong commit": func(w *fakeWorld) { w.noVersion = false },
		"http 502":     func(w *fakeWorld) { w.noVersion, w.down = false, true },
	} {
		t.Run(name, func(t *testing.T) {
			w := outage("oldsha0000000")
			h, id := releaseFlow(t, w, nil, releaseWithOutage(liveUnreachable))
			toLive(h, id)
			w.set(tweak)
			waitOutLive(t, h, id)
			if v := liveVisit(t, h, id); v.Outcome != "timeout" {
				t.Fatalf("live: %s %q", v.Outcome, v.Summary)
			}
		})
	}
}

// One answer anywhere in the wait rules out unreachable, even if the endpoint
// then goes dark again.
func TestWaitForDeployAnswerThenSilenceIsTimeout(t *testing.T) {
	w := outage("oldsha0000000")
	h, id := releaseFlow(t, w, nil, releaseWithOutage(liveUnreachable))
	w.set(func(w *fakeWorld) { w.noVersion = false })
	toLive(h, id)
	h.e.Tick(h.ctx) // answers with the old commit
	w.set(func(w *fakeWorld) { w.noVersion = true })
	h.e.Tick(h.ctx)
	waitOutLive(t, h, id)
	if v := liveVisit(t, h, id); v.Outcome != "timeout" {
		t.Fatalf("live: %s %q", v.Outcome, v.Summary)
	}
}

// If production comes back while the flow keeps probing, the release goes
// through the normal deployed and health path and the run succeeds.
func TestUnreachableThenRecoveredReleaseSucceeds(t *testing.T) {
	w := outage("oldsha0000000")
	h, id := releaseFlow(t, w, nil, releaseWithOutage(`    live:
      type: action
      action: wait_for_deploy
      outcomes: [deployed, timeout, unreachable]
      max_visits: 3
      on_exhausted: report
      next: { deployed: soak, timeout: revert, unreachable: live }`))
	waitOutLive(t, h, id)
	if got := h.path(id); !strings.Contains(got, "live:unreachable") {
		t.Fatalf("path %s", got)
	}
	w.set(func(w *fakeWorld) { w.noVersion, w.version = false, "mergedsha0000001" })
	for i := 0; i < 8 && !store.RunDone(h.run(id).Status); i++ {
		h.e.Tick(h.ctx)
		time.Sleep(60 * time.Millisecond)
	}
	if r := h.run(id); r.Status != store.RunSucceeded || strings.Contains(h.path(id), "revert") {
		t.Fatalf("%s: %s", r.Status, h.path(id))
	}
}
