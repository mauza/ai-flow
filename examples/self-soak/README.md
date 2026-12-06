# Self-release health checks

[`health.yaml`](health.yaml) is both a reusable Project `spec.deploy.health`
fragment and the exact fixture used in the regression tests. Replace `job="self"`,
`instance="target"`, and `project="ai-flow"` throughout with the labels in your
metrics backend. Scope the selectors to **one** control-plane scrape target and
one configured project; use a stable target label that survives rollout. The
heartbeat is target-wide and has no `project` label. Do not aggregate across
installations or replicas: another process could hide a stall.

## Rules and thresholds

Both instant queries return one unlabeled `0` (passes) or `1` (violation), with
`max: 0` and `require_sample: true`.

| Check | When it returns `0` | When it returns `1` |
| --- | --- | --- |
| Scheduler heartbeat | The last matching heartbeat sample in `[5m]` reports a completed scheduler pass **less than 300 seconds old**, even when idle. A brief scrape gap is allowed. | The tick is at least 300 seconds old, or there is no matching sample in the window. |
| Dispatchable work without visit progress | The dispatchable gauge has a current sample **less than 60 seconds old**, and either a scrape observed zero dispatchable work in the last five minutes or at least one matching visit counter advanced in `[5m]` and was scraped **less than 60 seconds ago**. | The dispatchable gauge is missing or stale, or all observed backlog samples in the window are positive and neither counter shows a fresh advance. |

A zero in the backlog window breaks a sustained queue, including when runs are
queued but none can be admitted (for example, all slots are occupied). The
`[5m1ms]` range includes the sample exactly five minutes back in Prometheus's
left-open range. The check uses observed scrapes, not a claim about what happened
between them. Scrape every 30 seconds or faster. A counter advances if
`changes(...) > resets(...)`: a drop alone is not useful progress, but a start
or finish after a reset counts. Either counter is sufficient; if work stays
dispatchable, a missing counter cannot substitute for evidence of progress.
Counters report lifecycle events, not whether visits succeeded.

A **successful backend evaluation** that finds required series missing returns
an explicit `1` under these rules; it is not a healthy idle result. An HTTP or
query error, or an actual response with no usable numeric sample for an opted-in
check, is **inconclusive**. It cannot certify health or count toward that
check's violation streak. Without `require_sample`, an empty result still
counts as `0` for existing checks; `query_metrics` is unchanged.

With default `monitor-deploy` settings, the engine polls about every 15s and
soaks for at least 10m. Healthy requires two successful evaluations of each
configured check, a clean latest poll, and the elapsed soak duration. Two or
more consecutive violations on the same check spanning at least 90s
(`with.sustain`) produce `degraded` and name the check and value. Use the
existing `degraded → rollback-release → wait-for-rollback` path in the real
release flow; the rollback targets that run's merged SHA. If evidence stays
inconclusive, the soak ends in `timeout` (default action deadline 30m). Check
that the active release flow routes **soak** `timeout` to report unconfirmed
health and fail, not to automatic rollback or source revert. The checked-in
[release-pipeline example](../templates/release-pipeline.yaml) routes it this
way, but example changes do not update saved flows. Version and validate any
production routing change explicitly.

## Bootstrap, activate, and verify

1. **Bootstrap the exporter first.** Ship the binary that exports the scheduler
   timestamp, dispatchable gauge, and durable visit counters and understands
   `require_sample`. Let the bootstrap release finish its original, pinned
   soak. Confirm `/api/version` on the deployed control plane and the four
   metric families at `/metrics`, including project series at zero. Confirm
   the intended target is scraped by the backend at `Environment.metrics.url`
   and wait for at least five minutes of scrapes. Execute both exact queries
   against that backend with the real labels before activation. Confirm the
   selector and data, not just an HTTP 200.
2. **Activate in the canonical deployment configuration.** In the config
   source that owns the production Project (not this example, a sandbox, or
   a temporary Settings override), record the prior `deploy.health` and append
   the two scoped entries alongside existing checks. Apply through the normal
   deployment process. Record the configuration revision and confirm both
   queries, `max: 0`, and `require_sample: true` in the effective production
   Project in Settings. An already admitted run, even a queued one, will not
   pick up this change.
3. **Start a fresh, non-merging production soak.** Record the full live SHA of
   the bootstrap binary. Validate and save a manual flow like the one below
   against the actual self-deploying Project; start a **new** run of that saved
   version after activation (UI Run, or `POST /api/flows/<name>/runs` with
   `{"version": <saved version>}`). Do not resume the bootstrap run. The
   verification flow is observation-only: it checks the version, then soaks;
   it has no merge, rollback dispatch, or revert. The real release flow retains
   the rollback path. Avoid overlapping release soaks during verification.

```yaml
apiVersion: ai-flow/v1alpha1
kind: Flow
metadata:
  name: verify-self-soak
  project: replace-with-self-deploying-project
  start: manual
spec:
  start: live
  nodes:
    live:
      uses: preset/wait-for-deploy
      with: { expect: "REPLACE_WITH_FULL_LIVE_SHA" }
      next: { deployed: soak, timeout: $fail, unreachable: $fail }
    soak:
      uses: preset/monitor-deploy
      with: { duration: 10m, sustain: 90s }
      timeout: 30m
      next: { healthy: $success, degraded: $fail, timeout: $fail }
```

Capture the run ID, saved flow version, live SHA (before and after), visit
start/end times, outcomes, and `violations`/`polls` from the run view or
`GET /api/runs/<id>`. Record the two exact pinned query strings and thresholds:
inspect `runs.snapshot` for that run in an authorized, consistent read-only
SQLite backup (`.resolved.Project.spec.deploy.health` in the snapshot JSON).
Do not publish the full snapshot or query credentials. The run API does not
expose that snapshot, and current Settings alone is not evidence of what the
run used. If snapshot access is unavailable, record the effective config at
admission and match both queries from that config to the run's backend traffic.

Collect backend query/access logs or a query trace during the soak showing
**both** exact `/api/v1/query` expressions requested by the control plane at
multiple poll times. Record each query's timestamp, HTTP/API status, and numeric
result; if the logs only show requests, replay the exact expressions at the
recorded poll times against the same backend and label the results as replays:

```sh
curl -fsS -G "${METRICS_URL%/}/api/v1/query" \
  --data-urlencode "query=$EXACT_PINNED_QUERY" \
  --data-urlencode "time=$POLL_UTC"
```

Repeat for the other query. A healthy visit summary or manual query alone is
not evidence that the soak evaluated both queries. If only idle was observed,
report that limit; a `0` from the idle branch does not verify work advanced.
Use ordinary queued work and capture the gauge and visit-counter samples if
claiming live progress under load. Do not inject a production stall or dispatch
rollback just to test the path.

**Reversal:** Restore the prior health list through the canonical config source
and verify effective Settings again. This affects new runs only. If a pinned
soak must stop using the rules, explicitly cancel it and start a fresh run after
reversal; inspect whether it already merged or dispatched rollback first. A
config reversal is not a release rollback. Remove the rules before downgrading
to a binary that does not export or understand them.

## Local verification

```sh
go test ./internal/engine -run '^TestSelfSoak' -count=1 -v
```

`TestSelfSoakPromQL` runs the exact expressions in the Prometheus Go engine,
covering idle, the five-minute boundary, missing/stale series, unrelated
labels, dispatchability, progress, and resets. `TestSelfSoakReleaseRouting`
runs the checked-in release-pipeline example from CI and evaluates the pinned
queries despite a config change. A sustained violation dispatches one fake
rollback for the merged SHA; after the workflow completes, the version wait
requires each probe's own pre-merge version before triage. Workflow failure or
timeout reaches triage, while restoration timeout or unreachable probes report
an unconfirmed rollback. Explicit zero succeeds; required empty/nonfinite
results and backend failures time out and report unconfirmed health without
dispatching rollback.
An error between bad polls breaks the streak. These tests need no external
backend and do not verify the production flow, config activation, or a fresh
live soak.
