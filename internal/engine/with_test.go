package engine_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/store"
)

func metricsServer(t *testing.T, queries *[]string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*queries = append(*queries, r.URL.Query().Get("query"))
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0"]}]}}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Run r-163cb58a87 (http-5xx-route-triage): an agent wrote its queries_json
// output as a list of PromQL strings and query_metrics failed with
// "cannot unmarshal string into .0 of type config.HealthQuery" after the run
// had spent 192K tokens. Strings are accepted as queries.
func TestQueryMetricsAcceptsQueriesFromAnAgentAsStrings(t *testing.T) {
	var got []string
	h := newHarness(t)
	h.cfg.Env.Metrics.URL = metricsServer(t, &got)
	id := h.flow(header + `  start: inspect_telemetry
  nodes:
    inspect_telemetry:
      type: agent
      model: ` + testModel + `
      prompt: Find the metric schema.
      outputs: {queries_json: string}
      outcomes: [ready, cannot_query]
      next: {cannot_query: $fail, ready: query_routes}
    query_routes:
      uses: preset/query-prod-metrics
      with:
        queries: ${{ nodes.inspect_telemetry.outputs.queries_json }}
      next: {alert: $fail, ok: $success, unavailable: $fail}
`)
	h.finish(id, "ready", map[string]any{"queries_json": `["sum(increase(http_requests_total{status=~\"5..\"}[1h])) by (route)"]`})
	r := h.run(id)
	if r.Status != store.RunSucceeded {
		t.Fatalf("%s: %s (%s)", r.Status, r.Error, h.path(id))
	}
	if len(got) != 1 || !strings.HasPrefix(got[0], "sum(increase(http_requests_total") {
		t.Fatalf("queried %q", got)
	}
}

// A literal YAML list reached the action as Go's fmt.Sprint of the value
// ("[map[name:n ...]]"), never as JSON.
func TestQueryMetricsLiteralYAMLListReachesTheAction(t *testing.T) {
	var got []string
	h := newHarness(t)
	h.cfg.Env.Metrics.URL = metricsServer(t, &got)
	id := h.flow(header + `  start: q
  nodes:
    q:
      type: action
      action: query_metrics
      with:
        queries:
          - {name: restarts, query: restarts_total, max: 0}
          - up
      next: {alert: $fail, ok: $success, unavailable: $fail}
`)
	if r := h.run(id); r.Status != store.RunSucceeded {
		t.Fatalf("%s: %s (%s)", r.Status, r.Error, h.path(id))
	}
	if len(got) != 2 || got[0] != "restarts_total" || got[1] != "up" {
		t.Fatalf("queried %q", got)
	}
}
