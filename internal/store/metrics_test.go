package store

import (
	"testing"
	"testing/synctest"
)

func TestVisitMetricsSurviveFlowDeletion(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	run := &Run{ID: "run", Project: "project", FlowName: "flow", FlowVersion: 1, Status: RunRunning}
	_, err := s.SaveFlow(ctx, &FlowVersion{Name: run.FlowName})
	check(t, err)
	check(t, s.CreateRun(ctx, run))
	v, err := s.AddVisit(ctx, run.ID, "step", "check")
	check(t, err)
	for _, stamp := range []int64{1, 2} {
		check(t, s.UpdateVisit(ctx, run.ID, v.Seq, map[string]any{"status": VisitRunning, "started_at": stamp}))
	}
	check(t, s.SetRunState(ctx, run, RunCanceled, "canceled", 3))
	_, err = s.DeleteFlow(ctx, run.FlowName)
	check(t, err)
	m, err := s.RunMetrics(ctx)
	check(t, err)
	if got := m.Visits[run.Project]; got != [2]int64{1, 1} {
		t.Fatalf("visit counts after replay and deletion = %v, want [1 1]", got)
	}
}

func TestMetricsSnapshotDuringWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		run := &Run{ID: "run", Project: "project", FlowName: "flow", FlowVersion: 1, Status: RunRunning}
		check(t, s.CreateRun(ctx, run))
		_, err := s.SaveFlow(ctx, &FlowVersion{Name: run.FlowName})
		check(t, err)
		visit, err := s.AddVisit(ctx, run.ID, "ship", "action")
		check(t, err)
		const key = "schedule-limit/project/periodic"
		writer := make(chan error, 1)
		check(t, s.ReadSnapshot(ctx, func(reader *Reader) error {
			m, err := reader.RunMetrics(ctx)
			check(t, err)
			if len(m.Finishes) != 0 || len(m.Statuses) != 1 || m.Statuses[0].Outcome != RunRunning {
				t.Fatalf("unexpected initial run metrics: %+v", m)
			}
			go func() {
				if err := s.SetRunState(ctx, run, RunSucceeded, "", Now()); err != nil {
					writer <- err
					return
				}
				writer <- s.SetKV(ctx, key, "hold")
			}()
			synctest.Wait() // The lifecycle writer must wait for the shared snapshot.
			select {
			case err := <-writer:
				t.Fatalf("writer completed before snapshot closed: %v", err)
			default:
			}
			runs, err := reader.ListRuns(ctx, RunFilter{Project: run.Project})
			check(t, err)
			if len(runs) != 1 || runs[0].Status != RunRunning {
				t.Fatalf("release scan did not see initial run state: %+v", runs)
			}
			_, err = reader.GetFlow(ctx, run.FlowName, run.FlowVersion)
			check(t, err)
			visits, err := reader.Visits(ctx, run.ID)
			check(t, err)
			if len(visits) != 1 || visits[0].Seq != visit.Seq {
				t.Fatalf("unexpected visits: %+v", visits)
			}
			_, err = reader.GetKV(ctx, key)
			if err != ErrNotFound {
				t.Fatalf("GetKV missing key: %v", err)
			}
			holds, err := reader.ListKV(ctx, "schedule-limit/")
			check(t, err)
			if len(holds) != 0 {
				t.Fatalf("unexpected holds in initial snapshot: %+v", holds)
			}
			return nil
		}))
		check(t, <-writer)
		check(t, s.ReadSnapshot(ctx, func(reader *Reader) error {
			m, err := reader.RunMetrics(ctx)
			check(t, err)
			if len(m.Finishes) != 1 || m.Finishes[0].Outcome != RunSucceeded || len(m.Statuses) != 1 || m.Statuses[0].Outcome != RunSucceeded {
				t.Fatalf("next snapshot did not see the finish: %+v", m)
			}
			holds, err := reader.ListKV(ctx, "schedule-limit/")
			check(t, err)
			if holds[key] != "hold" {
				t.Fatalf("next snapshot did not see the hold: %+v", holds)
			}
			return nil
		}))
	})
}
