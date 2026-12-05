package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/store"
)

var prometheusEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func metricLabel(value string) string { return `"` + prometheusEscape.Replace(value) + `"` }

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	var buf bytes.Buffer
	if err := s.collectMetrics(ctx, &buf); err != nil {
		slog.Warn("collect control-plane metrics", "err", err)
		http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) collectMetrics(ctx context.Context, b *bytes.Buffer) error {
	cfg := s.app.Cfg.Current()
	m, err := s.app.Metrics(ctx, cfg)
	if err != nil {
		return err
	}
	runs, releases, holds := m.Runs, m.Releases, m.Holds
	fmt.Fprintln(b, "# TYPE ai_flow_scheduler_heartbeat_timestamp_seconds gauge")
	if m.SchedulerHeartbeat != 0 {
		fmt.Fprintf(b, "ai_flow_scheduler_heartbeat_timestamp_seconds %d\n", m.SchedulerHeartbeat)
	}
	fmt.Fprintln(b, "# TYPE ai_flow_finished_runs_total counter")
	for _, v := range runs.Finishes {
		if cfg.Projects[v.Project] != nil {
			fmt.Fprintf(b, "ai_flow_finished_runs_total{project=%s,outcome=%s,cause=%s} %d\n", metricLabel(v.Project), metricLabel(v.Outcome), metricLabel(v.Cause), v.Count)
		}
	}
	fmt.Fprintln(b, "# TYPE ai_flow_runs gauge")
	for _, v := range runs.Statuses {
		switch v.Outcome {
		case store.RunQueued, store.RunRunning, store.RunWaiting, store.RunSucceeded, store.RunFailed, store.RunCanceled:
			if cfg.Projects[v.Project] != nil {
				fmt.Fprintf(b, "ai_flow_runs{project=%s,outcome=%s} %d\n", metricLabel(v.Project), metricLabel(v.Outcome), v.Count)
			}
		}
	}
	projects := slices.Sorted(maps.Keys(cfg.Projects))
	for _, f := range []struct {
		name, typ string
		value     func(string) int64
	}{
		{"merged_releases_total", "counter", func(p string) int64 { return releases[p].Merged }},
		{"rollbacks_total", "counter", func(p string) int64 { return releases[p].Rollbacks }},
		{"verified_restorations_total", "counter", func(p string) int64 { return releases[p].Restorations }},
		{"source_reverts_total", "counter", func(p string) int64 { return releases[p].Reverts }},
		{"verified_shipments_total", "counter", func(p string) int64 { return releases[p].Verified }},
		{"shipped_changes_7d", "gauge", func(p string) int64 { return releases[p].Live7d }},
		{"run_tokens_total", "counter", func(p string) int64 { return runs.Tokens[p][0] }},
		{"run_uncached_tokens_total", "counter", func(p string) int64 { return runs.Tokens[p][1] }},
		{"visits_started_total", "counter", func(p string) int64 { return runs.VisitProgress[p][0] }},
		{"visits_finished_total", "counter", func(p string) int64 { return runs.VisitProgress[p][1] }},
		{"runnable_queued_runs", "gauge", func(p string) int64 { return m.RunnableQueued[p] }},
	} {
		fmt.Fprintf(b, "# TYPE ai_flow_%s %s\n", f.name, f.typ)
		for _, p := range projects {
			fmt.Fprintf(b, "ai_flow_%s{project=%s} %d\n", f.name, metricLabel(p), f.value(p))
		}
	}
	fmt.Fprintln(b, "# TYPE ai_flow_schedule_limit_skip_seconds gauge")
	for _, p := range projects {
		for _, sc := range cfg.Projects[p].Spec.Schedules {
			fmt.Fprintf(b, "ai_flow_schedule_limit_skip_seconds{project=%s,schedule=%s} %g\n", metricLabel(p), metricLabel(sc.Name), holds[p][sc.Name])
		}
	}
	return nil
}
