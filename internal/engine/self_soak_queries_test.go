package engine_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
	"sigs.k8s.io/yaml"
)

func selfSoakHealth(t *testing.T) []config.HealthQuery {
	t.Helper()
	raw, err := os.ReadFile("testdata/self-soak/project.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var project config.Project
	if err := yaml.Unmarshal(raw, &project); err != nil {
		t.Fatal(err)
	}
	if project.Spec.Deploy == nil || len(project.Spec.Deploy.Health) != 2 {
		t.Fatal("fixture must define both self-soak health queries")
	}
	for _, check := range project.Spec.Deploy.Health {
		if check.Max != 0 {
			t.Fatalf("%s: want max 0, got %v", check.Name, check.Max)
		}
	}

	return project.Spec.Deploy.Health
}

// Evaluate the exact deploy.health expressions with Prometheus, not a stub of
// the query API. Put promtool on PATH to run this test.
func TestSelfSoakDeployHealthQueries(t *testing.T) {
	promtool, err := exec.LookPath("promtool")
	if err != nil {
		t.Skip("promtool not installed; required to evaluate the deploy.health PromQL fixtures")
	}
	health := selfSoakHealth(t)
	const (
		fresh   = "0 0 60 60 120 120 180 180 240 240 300 300 360"
		held    = "1+0x12"
		flat    = "9+0x12"
		growing = "1+1x12"
	)
	for _, tc := range []struct {
		name, at              string
		heartbeat, queued     string
		started, finished     string
		badHeartbeat, stalled int
	}{
		{name: "healthy idle (no queued series)", at: "6m", heartbeat: fresh, started: flat, finished: flat},
		{name: "heartbeat just under five minutes old", at: "4m59s", heartbeat: "0+0x12"},
		{name: "heartbeat five minutes old", at: "5m", heartbeat: "0+0x12", badHeartbeat: 1},
		{name: "heartbeat briefly absent but last tick recent", at: "4m59s", heartbeat: "0 stale"},
		{name: "heartbeat absent for five minutes", at: "5m30s", heartbeat: "0 stale", badHeartbeat: 1},
		{name: "startup before first tick", at: "30s", queued: held, started: "0", finished: "0", badHeartbeat: 1},
		{name: "startup after first tick", at: "1m", heartbeat: fresh, queued: held, started: flat, finished: flat},
		{name: "startup backlog younger than five minutes", at: "4m", heartbeat: fresh, queued: held, started: flat, finished: flat},
		{name: "startup backlog stalled for five minutes", at: "5m", heartbeat: fresh, queued: held, started: flat, finished: flat, stalled: 1},
		{name: "sustained queue with only one counter sample", at: "6m", heartbeat: fresh, queued: held, started: "9", finished: "9", stalled: 1},
		{name: "starts alone prove progress", at: "6m", heartbeat: fresh, queued: held, started: growing, finished: flat},
		{name: "finishes alone prove progress", at: "6m", heartbeat: fresh, queued: held, started: flat, finished: growing},
		{name: "backlog recently arrived", at: "6m", heartbeat: fresh, queued: "0 0 0 0 0 0 1+0x6", started: flat, finished: flat},
		{name: "queue drained then refilled", at: "6m", heartbeat: fresh, queued: "1 1 1 1 stale 1+0x7", started: flat, finished: flat},
		{name: "sustained queued stall", at: "6m", heartbeat: fresh, queued: held, started: flat, finished: flat, stalled: 1},
		{name: "queued but both counters missing", at: "6m", heartbeat: fresh, queued: held, stalled: 1},
		{name: "one missing counter cannot hide a stall", at: "6m", heartbeat: fresh, queued: held, finished: flat, stalled: 1},
		{name: "one missing counter cannot hide progress", at: "6m", heartbeat: fresh, queued: held, finished: growing},
		{name: "no self telemetry", at: "6m", badHeartbeat: 1},
		{name: "counter reset alone is not progress", at: "6m", heartbeat: fresh, queued: held, started: "9 9 9 9 0+0x8", finished: "9 9 9 9 0+0x8", stalled: 1},
		{name: "progress after counter reset", at: "6m", heartbeat: fresh, queued: held, started: "9 9 9 9 0+1x8", finished: flat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			series := []map[string]string{
				// Neither an unrelated project nor another control plane may mask a stall.
				{"series": `ai_flow_visits_started_total{job="self",project="other"}`, "values": growing},
				{"series": `ai_flow_scheduler_heartbeat_timestamp_seconds{job="other"}`, "values": fresh},
				{"series": `ai_flow_runs{job="other",project="ai-flow",outcome="queued"}`, "values": held},
				{"series": `ai_flow_visits_started_total{job="other",project="ai-flow"}`, "values": growing},
				{"series": `ai_flow_visits_finished_total{job="other",project="ai-flow"}`, "values": growing},
			}
			for _, s := range []struct{ name, values string }{
				{`ai_flow_scheduler_heartbeat_timestamp_seconds{job="self"}`, tc.heartbeat},
				{`ai_flow_runs{job="self",project="ai-flow",outcome="queued"}`, tc.queued},
				{`ai_flow_visits_started_total{job="self",project="ai-flow"}`, tc.started},
				{`ai_flow_visits_finished_total{job="self",project="ai-flow"}`, tc.finished},
			} {
				if s.values != "" {
					series = append(series, map[string]string{"series": s.name, "values": s.values})
				}
			}
			var evaluations []map[string]any
			for i, expected := range []int{tc.badHeartbeat, tc.stalled} {
				evaluations = append(evaluations, map[string]any{
					"expr": health[i].Query, "eval_time": tc.at,
					// Require an actual sample: check_health treats an empty result as zero.
					"exp_samples": []map[string]any{{"labels": "{}", "value": expected}},
				})
			}
			data, err := yaml.Marshal(map[string]any{
				"evaluation_interval": "30s",
				"tests": []map[string]any{{
					"interval": "30s", "input_series": series, "promql_expr_test": evaluations,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "queries.yaml")
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), promtool, "test", "rules", file).CombinedOutput(); err != nil {
				t.Fatalf("evaluate exact deploy.health queries: %v\n%s", err, out)
			}
		})
	}
}
