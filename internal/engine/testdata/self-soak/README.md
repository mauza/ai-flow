# Self-deploy health query contract

[`project.yaml`](project.yaml) contains the `spec.deploy.health` fragment for
an ai-flow project monitoring itself, not an active deployment. The Go test
loads the two expressions from that fragment and evaluates them with Prometheus
using timestamped samples. With `promtool` (tested with 3.5.0) on `PATH`, run:

```sh
go test ./internal/engine -run '^TestSelfSoakDeployHealthQueries$' -count=1 -v
```

Both expressions return an unlabeled `0` (pass) or `1` (violation), with
`max: 0`. This matters because `check_health` treats an empty successful query
as zero. Backend errors are different: they do not confirm health. A violation
must still meet the action's poll and sustain requirements to cause degradation.

- **Scheduler heartbeat:** The gauge holds the Unix timestamp in seconds of
  the most recent scheduler tick, including idle ticks. A sample of an old
  timestamp does not make it fresh. The last scraped value is usable through
  a brief scrape gap, but a tick at least five minutes old or no value in the
  trailing five minutes yields `1`. Before the first tick (no heartbeat), this
  also yields `1`; the action's sustain requirement is the startup grace.
- **Queued runs without visit progress:** The existing `ai_flow_runs` gauge
  must show queued work at every evaluated point in a five-minute window
  (30-second resolution). No history or no queued series is treated as no
  known backlog, so a newly visible queue or an idle project does not trip
  the check. The window is sampled evidence, not proof of continuous state
  between scrapes. Either visit starts or visit finishes are progress. Apply
  `increase` before aggregating so a reset to zero alone is not progress.
  Missing counters or too few samples are not evidence of progress; a
  sustained queue without a measurable increase yields `1`.

The selectors assume one control plane and a self-project named `ai-flow`.
Scope **all** selectors to the same control plane in a shared backend and
substitute the configured project name if needed. Roll out and scrape the
exporter before enabling these queries in the externally managed Project
config. A run uses its pinned deploy config, so enabling the queries will not
retroactively change an in-flight soak. The sandbox Project is not the live
self-deploy config.
