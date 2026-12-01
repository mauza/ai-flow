package app_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/app"
	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/store"
)

func TestFleetEvidenceScheduleAppendsToTaskBody(t *testing.T) {
	task := func(evidence string) config.ProjectSchedule {
		return config.ProjectSchedule{Name: "self-" + evidence, Every: flow.Duration{Duration: time.Hour},
			Task: &config.ScheduleTask{Title: "Audit", Body: "Use template/continuous-audit.", Evidence: evidence, Window: flow.Duration{Duration: 48 * time.Hour}}}
	}
	e := newSched(t, task("fleet"), task(""))

	body := func(name string) string {
		s := e.trigger(name, false)
		tk, err := e.st.GetTask(e.ctx, s.LastTaskID)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Body
	}
	got := body("self-fleet")
	if !strings.HasPrefix(got, "Use template/continuous-audit.\n\n## Fleet evidence (2d)\n") || !strings.Contains(got, "### Failed runs by cause") {
		t.Fatalf("evidence missing from the task body:\n%s", got)
	}
	if got := body("self-"); got != "Use template/continuous-audit." {
		t.Fatalf("a schedule without evidence changed its body: %q", got)
	}
}

func TestFleetEvidenceDoesNotBlockUnrelatedSchedule(t *testing.T) {
	const wait = 2 * time.Second
	fleet := config.ProjectSchedule{Name: "audit", Task: &config.ScheduleTask{Title: "Audit", Evidence: "fleet"}, Every: flow.Duration{Duration: time.Hour}}
	other := config.ProjectSchedule{Name: "routine", Task: &config.ScheduleTask{Title: "Routine"}, Every: fleet.Every}
	e := newSched(t, fleet)
	sandbox := e.cfg.Projects["sandbox"]
	e.cfg.Catalog.Grants[sandbox.Spec.Repo].URL = "https://github.com/o/sandbox.git"
	e.cfg.Catalog.Grants["repo/other"] = &config.Grant{Kind: config.GrantGit, URL: "https://github.com/o/other.git"}
	p := *sandbox
	p.Metadata.Name, p.Spec.Repo, p.Spec.Schedules = "other", "repo/other", []config.ProjectSchedule{other}
	e.cfg.Projects["other"] = &p

	entered, release := make(chan struct{}), make(chan struct{})
	markEntered := sync.OnceFunc(func() { close(entered) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/sandbox/pulls":
			fmt.Fprint(w, `[{"number":7,"head":{"ref":"ai-flow/audit","sha":"abc"}}]`)
		case "/repos/o/sandbox/pulls/7":
			// The open-PR guard only lists pulls; only fleet evidence reads PR details.
			markEntered()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, `{"number":7,"state":"open"}`)
		case "/repos/o/other/pulls":
			fmt.Fprint(w, `[]`)
		case "/repos/o/sandbox/commits/abc/check-runs":
			fmt.Fprint(w, `{"check_runs":[]}`)
		case "/repos/o/sandbox/commits/abc/status":
			fmt.Fprint(w, `{"statuses":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	defer close(release) // Release the handler before cleanup waits for either trigger.

	e.a.GitHub = github.New(srv.URL, "t")
	ctx, cancel := context.WithTimeout(e.ctx, 4*wait)
	t.Cleanup(cancel)
	trigger := func(project, name string) <-chan struct{} {
		done := make(chan struct{})
		var taskID string
		go func() {
			defer close(done)
			st, err := e.a.TriggerSchedule(ctx, project, name, false)
			if err != nil || st == nil || st.LastStatus != "started" || st.LastTaskID == "" {
				t.Errorf("%s/%s did not enqueue: state=%+v, err=%v", project, name, st, err)
				return
			}
			taskID = st.LastTaskID
			task, err := e.st.GetTask(ctx, taskID)
			if err != nil || task.Project != project || task.Source != "schedule" {
				t.Errorf("%s/%s did not persist its scheduled task: task=%+v, err=%v", project, name, task, err)
			}
		}()
		t.Cleanup(func() {
			select {
			case <-done:
			case <-time.After(wait):
				t.Errorf("%s/%s did not finish after releasing the GitHub fake", project, name)
				return
			}
			// Let the background planner finish before newSched closes the store.
			deadline := time.Now().Add(wait)
			for e.a.Planning(taskID) {
				if time.Now().After(deadline) {
					t.Errorf("planning for %s/%s did not finish", project, name)
					break
				}
				time.Sleep(time.Millisecond)
			}
		})
		return done
	}

	fleetDone := trigger("sandbox", fleet.Name)
	select {
	case <-entered:
	case <-fleetDone:
		t.Fatal("fleet trigger finished without reaching the GitHub fake")
	case <-time.After(wait):
		t.Fatal("fleet trigger did not reach the GitHub fake")
	}

	select {
	case <-trigger("other", other.Name):
	case <-fleetDone:
		t.Fatal("fleet trigger finished while the GitHub fake was blocked")
	case <-time.After(wait):
		t.Error("unrelated schedule did not enqueue while fleet GitHub evidence was blocked")
	}
}

func TestFleetScheduleWorker(t *testing.T) {
	for _, action := range []string{"tick", "pause", "cancel", "backlog", "open PRs"} {
		t.Run(action, func(t *testing.T) {
			fleet := config.ProjectSchedule{Name: "audit", Every: flow.Duration{Duration: time.Hour},
				Task: &config.ScheduleTask{Title: "Audit", Evidence: "fleet"}}
			e := newSched(t, fleet)
			e.cfg.Catalog.Grants[e.cfg.Projects["sandbox"].Spec.Repo].URL = "https://github.com/o/sandbox.git"
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/repos/o/sandbox/pulls" {
					n := calls.Add(1)
					if n == 1 {
						close(entered)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					if action == "open PRs" && n > 1 {
						fmt.Fprint(w, `[{"head":{"ref":"ai-flow/one"}},{"head":{"ref":"ai-flow/two"}}]`)
					} else {
						fmt.Fprint(w, `[]`)
					}
					return
				}
				http.NotFound(w, r)
			}))
			e.a.GitHub = github.New(srv.URL, "t")
			t.Cleanup(srv.Close)
			var workers sync.WaitGroup
			t.Cleanup(workers.Wait)
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			defer unblock()
			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			type result struct {
				st  *app.ScheduleState
				err error
			}
			trigger := func(ctx context.Context, force bool) <-chan result {
				ch := make(chan result, 1)
				workers.Go(func() {
					st, err := e.a.TriggerSchedule(ctx, "sandbox", fleet.Name, force)
					ch <- result{st, err}
				})
				return ch
			}
			await := func(ch <-chan result) result {
				t.Helper()
				select {
				case got := <-ch:
					return got
				case <-ctx.Done():
					t.Fatal("trigger did not return")
					return result{}
				}
			}
			ticks := func() <-chan struct{} {
				done := make(chan struct{})
				workers.Go(func() {
					defer close(done)
					for range 3 {
						e.a.TickSchedules(ctx)
					}
				})
				return done
			}
			var first <-chan result
			if action == "tick" {
				done := ticks()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("ticks waited for fleet evidence")
				}
			} else {
				first = trigger(attempt, false)
			}
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("worker did not reach GitHub")
			}
			if got := await(trigger(ctx, true)); got.err == nil || !strings.Contains(got.err.Error(), "already in progress") {
				t.Fatalf("overlap should be rejected without waiting: %+v", got)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("overlapping triggers issued %d GitHub calls, want 1", got)
			}

			var taskID string
			switch action {
			case "tick":
				unblock()
				for taskID == "" {
					views := e.a.ListSchedules(ctx, "sandbox")
					taskID = views[0].State.LastTaskID
					if ctx.Err() != nil {
						t.Fatal("tick did not enqueue after collection")
					}
					time.Sleep(time.Millisecond)
				}
			case "pause":
				if err := e.a.PauseSchedule(ctx, "sandbox", fleet.Name, true); err != nil {
					t.Fatal(err)
				}
				unblock()
				if got := await(first); got.err == nil || !strings.Contains(got.err.Error(), "paused") {
					t.Fatalf("pause guard was not rechecked: %+v", got)
				}
			case "cancel":
				cancel()
				if got := await(first); !errors.Is(got.err, context.Canceled) {
					t.Fatalf("cancellation was not propagated: %+v", got)
				}
			case "backlog":
				if err := e.st.CreateRun(ctx, &store.Run{ID: "active", Project: "sandbox", Status: store.RunRunning}); err != nil {
					t.Fatal(err)
				}
				unblock()
				if got := await(first); got.err != nil || got.st == nil || got.st.LastStatus != "skipped" || !strings.Contains(got.st.LastReason, "1 run(s) active") {
					t.Fatalf("backlog guard was not rechecked: %+v", got)
				}
			case "open PRs":
				unblock()
				if got := await(first); got.err != nil || got.st == nil || got.st.LastStatus != "skipped" || !strings.Contains(got.st.LastReason, "2 ai-flow pull request(s)") {
					t.Fatalf("open PR guard was not refreshed: %+v", got)
				}
			}
			if action != "tick" {
				tasks, err := e.st.ListTasks(ctx)
				if err != nil || len(tasks) != 0 {
					t.Fatalf("abandoned attempt enqueued work: tasks=%v, err=%v", tasks, err)
				}
				// Force bypasses the guard but must still acquire the worker slot.
				got := await(trigger(ctx, true))
				if got.err != nil || got.st == nil || got.st.LastStatus != "started" {
					t.Fatalf("worker slot not released: %+v", got)
				}
				taskID = got.st.LastTaskID
			}
			for e.a.Planning(taskID) && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
		})
	}
}
