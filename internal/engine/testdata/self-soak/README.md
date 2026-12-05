# Self-deploy health query contract

[`project.yaml`](project.yaml) contains the `spec.deploy.health` fragment for
an ai-flow project monitoring itself, not an active deployment. The Go test
loads the two expressions from that fragment and evaluates them with Prometheus
using timestamped samples. With `promtool` (tested with 3.5.0) on `PATH`, run:

```sh
go test ./internal/engine -run '^TestSelfSoak' -count=1 -v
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

The fixture uses the synthetic scrape label `job="self"` and the
self-project name `ai-flow`; it includes unrelated series to verify isolation.
Use the actual control-plane scrape labels and project name in the externally
managed Project config. The sandbox Project is not the live self-deploy config.

Roll out the exporter and confirm the production backend scrapes its series
before appending these `max: 0` checks to `spec.deploy.health`. Preserve the
existing checks and verify the externally managed entry was loaded into the
live configuration without a config merge error.

A run pins its deploy config at creation, even if it is still queued. The
`monitor-deploy` test shows that recreating the engine does not refresh an old
snapshot, and that a run created after activation queries both new rules and
the existing check. On the real release path, verify the soak run's resolved
snapshot includes the rules and its version check confirms the target commit;
seeing the rules in current configuration alone is not evidence. Use a run
created after activation, or explicitly refresh an eligible resumed run at
the appropriate node while preserving that version gate. An already-pinned
release run does not start using the rules just because its binary restarted.
