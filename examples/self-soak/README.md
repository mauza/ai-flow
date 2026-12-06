# Self-soak query regression fixture

[`health.yaml`](health.yaml) is the `spec.deploy.health` fragment exercised by
both Go tests. Its `job="self"`, `instance="target"`, and `project="ai-flow"`
labels are synthetic test selectors, not installation defaults. The checked-in
baseline is intentionally red; do not activate it as written.

Run the regression tests without Docker, a Prometheus server, or `promtool`:

```sh
go test ./internal/engine -run '^TestSelfSoak' -count=1 -v
```

`TestSelfSoakPromQL` requires each exact expression to return one unlabeled
sample, `0` for healthy or `1` for violation. With the prior candidate queries
from `ed5744d`, the following cases reproduced before any behavior change:

| Case | Want | Baseline |
| --- | --- | --- |
| Target heartbeat missing, unrelated target heartbeat fresh | `1` | `0` |
| Queued work exists but none is dispatchable | `0` | `1` |
| Sustained dispatchable work, no visit progress | `1` | `0` |
| Sustained dispatchable work with reset-only or missing counters | `1` | `0` |
| Sustained dispatchable work with progress only on unrelated series | `1` | `0` |
| Dispatchable stall on the release path | `soak:degraded` and one rollback dispatch | `soak:healthy` |

`TestSelfSoakReleaseRouting` uses the real `monitor-deploy` and
`rollback-release` presets and a fake workflow API. The baseline stale-heartbeat
case reaches `degraded` and dispatches exactly once for the merged SHA. Explicit
zero and successful empty-vector responses both preserve the current healthy
behavior; a backend error remains inconclusive until timeout. Missing metric
series are tested in PromQL, separately from an empty API response. No live
release, workflow dispatch, or fault injection is involved.
