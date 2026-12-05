package app

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/store"
)

func TestSchedulerHeartbeatWaitsForPassCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _ := newQuotaStartApp(t)
		cfg := a.Cfg.Current()
		project := cfg.Projects["sandbox"]
		project.Spec.Schedules = nil
		a.tickSchedules(t.Context())
		last := time.Now().Unix()

		// Even a pass with no due work can block in queued-run admission.
		disabled := false
		project.Spec.Schedules = []config.ProjectSchedule{{Name: "idle", Enabled: &disabled}}
		time.Sleep(time.Minute)
		var blocked int64
		// Hold the store's only connection while the next pass tries to read it.
		if err := a.Store.ReadSnapshot(t.Context(), func(*store.Reader) error {
			go a.tickSchedules(t.Context())
			synctest.Wait()
			time.Sleep(5 * time.Minute)
			blocked = a.schedulerHeartbeat.Load()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		if blocked != last {
			t.Errorf("heartbeat during blocked pass = %d, want %d", blocked, last)
		}
		if got, want := a.schedulerHeartbeat.Load(), time.Now().Unix(); got != want {
			t.Errorf("heartbeat after pass completes = %d, want %d", got, want)
		}
	})
}
