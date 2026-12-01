package app_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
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
