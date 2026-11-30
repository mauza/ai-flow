package config

import (
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/flow"
)

func TestScheduleTaskEvidenceValidation(t *testing.T) {
	check := func(task ScheduleTask) error {
		cfg, err := Load("../../deploy/config")
		if err != nil {
			t.Fatal(err)
		}
		task.Title = "t"
		cfg.Projects["sandbox"].Spec.Schedules = []ProjectSchedule{{Name: "s", Every: flow.Duration{Duration: time.Hour}, Task: &task}}
		return cfg.check()
	}
	if err := check(ScheduleTask{Evidence: "fleet", Window: flow.Duration{Duration: 48 * time.Hour}}); err != nil {
		t.Fatal(err)
	}
	if got := (ScheduleTask{}).EffectiveWindow(); got != 7*24*time.Hour {
		t.Fatalf("default window %v", got)
	}
	for _, bad := range []ScheduleTask{
		{Evidence: "all"},
		{Window: flow.Duration{Duration: time.Hour}}, // a window without evidence
		{Evidence: "fleet", Window: flow.Duration{Duration: 100 * 24 * time.Hour}},
	} {
		if err := check(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestAutoApplyDefaults(t *testing.T) {
	if (Improvement{}).AutoApply || (Improvement{}).EffectiveAutoApplyMax() != 1 || (Improvement{AutoApplyMaxPerDay: 3}).EffectiveAutoApplyMax() != 3 {
		t.Fatal("auto apply must default off with a cap of 1")
	}
}
