package app_test

import (
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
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
