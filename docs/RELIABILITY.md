# Reliability and recovery

## Runs and restarts

Run/task lifecycle writes and visit transitions commit together in SQLite.
The engine reconciles persisted pending visits after startup, including gates,
switches and actions. Jobs have deterministic identities persisted before launch;
an uncertain launch response is reconciled before another launch is attempted.
Permanent configuration/authorization failures terminate the run. Transient
database/transport errors remain retryable. Pod cleanup must succeed before a
failed run releases its execution slot.

PR creation uses the existing branch lookup, including updating an existing
open PR's title/body on later action visits. A comment interrupted during
delivery fails with an explicit uncertainty message: automatic replay could
post it twice. An interrupted planner task appears as **Planning interrupted**;
use Re-plan, or repair and save its flow. Deleting a task does not prevent its
retained flows/runs from executing or completing.

Local subprocess identity is not durable across a control-plane restart.
Ambiguous local launches fail rather than risk duplicate execution. Recovery
of an external PR inherits the GitHub client's lookup of **open** PRs by branch.

## Outages are not bad releases

`wait_for_deploy` ends `timeout` when version endpoints answered but never with the
expected commit (or answered unhealthy), and, on a node that declares it,
`unreachable` when no poll of the whole wait got any HTTP answer. Whether anything
answered is kept in the visit, so a control-plane restart mid-wait does not change
the verdict. A flow must not roll back or revert on `unreachable`: it re-probes a
bounded while, then reports production unreachable and ends `$fail` with the merged
release left as it is. The failure reason names the outage, not the visit limit.

## Execution settings

New runs persist their resolved flow settings and runtime image references.
Sensitive environment values are not copied into snapshots. Dependencies still
read from live configuration (such as model definitions, repository grants,
skills and endpoint identities) are fingerprinted. Changed dependencies cause
an explicit configuration-drift failure instead of silent execution changes.
The fingerprint covers only what changes execution: a model's upstream, model
id, context size, reasoning flag and `llm` defaults; a grant's access; a
skill's files. Descriptions, notes, planner hints (size, tool use, cost
label), prices and `max_concurrency` can change while runs are active.
Settings refuses an edit that would fail active runs, naming them, unless you
confirm it. Current project/catalog authorization is checked when resolving
pinned settings. Concurrency admission remains current. When a new queued run
gets a slot, the engine rechecks quota against its pinned models. If there is no
usable declared fallback, the run stays queued with the hold reason and does not
occupy a slot. If a fallback is selected, its bindings are persisted with the
start; the saved flow and pinned runtime images are unchanged.

Existing databases migrate automatically. Legacy runs adopt the current
configuration once, recording a `snapshot_adopted` event; their original
configuration cannot be reconstructed. Image references and model identities
do not make mutable tags/provider aliases immutable: use pinned image digests
and stable model revisions where reproducibility is required.

## Budgets and grants

Monthly project spend is an exact SQL aggregate, not a paginated run listing.
The UTC month is attributed by **run creation time**. Database/resolution errors
return retriable HTTP 503 rather than treating an unavailable budget as zero.
These remain preflight spending checks, not reservations: simultaneous requests
can overshoot a cap by their in-flight usage.

Token budgets (`spec.budget.tokens`, the project's `tokens_per_run`) count output
and uncached prompt tokens since the latest resume. When one runs out, the LLM
proxy refuses the running step's next call, the runner asks the agent to finish,
and the proxy admits six more calls for that. No further model step starts, but
checks and actions do, so a finished change can still reach its pull request.

`spec.budget.wall` is the time since the run started or was last resumed, without
the time it waited at gates. It ends the run even in the middle of a step.

With `runs.cachePVC`, all steps of a project share a writable dependency cache.
Agents and the code they write can put anything in it, so a poisoned cache can
reach later runs of the same project. Leave it off if a project's runs must not
trust each other. Nothing prunes the Go module and npm caches.

Git, LLM and MCP execution grants require the token's current active visit.
Execution expires at its deadline; result/transcript delivery retains the
engine's additional 60-second reconciliation grace. Terminal result delivery
is idempotent and does not reopen a visit. Grant validity is checked per request;
already-running upstream requests are not forcibly interrupted by that check.

## Transcripts

Runner capture is bounded to a 4 MiB prefix with explicit truncation metadata.
Individual agent event lines are capped at 1 MiB. One periodic upload runs at a
time; shutdown waits for its bounded request before uploading the final capture.
Each request has a one-minute timeout, so final upload shutdown can take up to
two minutes. The broker rejects transcript bodies larger than 64 MiB with 413.

Final captures use content-addressed object keys. Each runner includes its
acknowledged final key in the result, and the broker validates it before accepting
that result. The **first accepted result** selects the visit's immutable final
transcript; an earlier attempt's upload alone does not seal the visit. Late
uploads and duplicate results cannot replace the selected artifact. An absent
final key selects no artifact rather than another attempt's capture. Unselected
objects are retained; automatic object retention/garbage collection is not part
of this change. Deleting a flow removes its runs' objects (`runs/<id>/`), best
effort after the database rows are gone. Publication serialization assumes one control plane, consistent
with the SQLite deployment.

## Health and operations

- `/healthz`: process liveness; independent of remote providers.
- `/readyz`: bounded SQLite check and local broker-listener availability;
  returns 503 when either is unavailable. The chart uses it for readiness.
- `/api/overview`: includes exact queue counts/oldest age and grouped node
  durations/failure categories, computed with SQL aggregates under a three-second
  deadline. The Runs page displays this summary. Failure categories describe
  recorded execution facts, not inferred provider causes.

Browsers reload resource snapshots on event-stream reconnection. The editor
pins the version being run, preserves pending planner proposals across tabs,
keeps a separate external-save conflict, and rejects stale validation responses.

## Control-plane Prometheus export

Scrape `GET /metrics` on the control-plane HTTP listener (with the API bearer
credential if configured). The pod broker and story-map JSON metrics are
unchanged. The scrape has a three-second deadline, uses local records only, and
returns 503 on collection failure. The table lists the exact labels emitted by
ai-flow, not scrape labels that Prometheus adds (such as `job` and `instance`).
`project` and `schedule` are configured names. Run IDs, task titles, PR numbers,
branch names, SHAs and URLs are not labels.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `ai_flow_scheduler_heartbeat_timestamp_seconds` | Gauge | none | Unix timestamp of the last completed periodic schedule pass, including idle passes. Zero until the first pass in this process. |
| `ai_flow_visits_started_total` | Counter | `project` | Visits that first recorded a start. A pending visit is not started until it enters execution or waiting. |
| `ai_flow_visits_finished_total` | Counter | `project` | Visits that first recorded completion, error or cancellation, including canceled visits that never started. |
| `ai_flow_dispatchable_work` | Gauge | `project` | Queued runs eligible for currently free engine slots, oldest eligible first. Running and waiting runs occupy slots; live quota holds exclude queued work with no admissible fallback. This is not the total queue depth. |
| `ai_flow_finished_runs_total` | Counter | `project`, `outcome`, `cause` | Terminal attempts (`outcome`: `succeeded`, `failed`, `canceled`). A finish commits with the lifecycle update, once per run and resume generation. Restart/replay is not a new attempt; explicit resume is. This is not a delivery verdict. |
| `ai_flow_runs` | Gauge | `project`, `outcome` | Distinct persisted runs by current status (the terminal statuses above plus `queued`, `running`, `waiting`). A resume moves a run out of the terminal bucket without undoing a previous finish. |
| `ai_flow_merged_releases_total` | Counter | `project` | Confirmed PR merges, including revert PRs and non-deploy merges, deduplicated by project, canonical repository and PR number. Merge SHA and GitHub merge time link release evidence; legacy records without merge time use the earliest recorded completion time. |
| `ai_flow_rollbacks_total` | Counter | `project` | Successful rollback workflows, deduplicated by project, repository and workflow run ID. Dispatch and workflow failures do not count. Workflow success alone is not proof of restoration. |
| `ai_flow_verified_restorations_total` | Counter | `project` | Those rollback workflows followed by version probes confirming the recorded pre-merge baseline (which can differ by probe) or previous artifact. This is version verification, not proof that an incident was resolved. |
| `ai_flow_source_reverts_total` | Counter | `project` | Distinct merged revert PRs on the deploy branch, linked to an original merge on the same target. The built-in revert path links the prepared commit to the merged PR head; older visits use the recorded revert preparation, PR opening and confirmed merge of that same PR. Preparing a branch, recording a ledger status, or just merging a second PR is not a completed revert. |
| `ai_flow_verified_shipments_total` | Counter | `project` | First verification of each distinct non-revert merge PR: version confirmation for the merged artifact followed by a positive health soak. Later undo does not erase the verification. This measures neither retention nor unique product cards. |
| `ai_flow_shipped_changes_7d` | Gauge | `project` | Distinct verified merges in the trailing seven days, with no recorded source revert, whose artifact is live and healthy or is a recorded first-parent ancestor of the live, healthy artifact on the same configured project, repository and deploy branch. The window uses merge time, not health confirmation or run completion. |
| `ai_flow_run_tokens_total`, `ai_flow_run_uncached_tokens_total` | Counter (each) | `project` | Gross recorded run input plus output, and input less cached input (floored at zero) plus output, respectively. Both include failed work and increment per recorded usage update, not per finish or resume. Planner and other non-run traffic is excluded. |
| `ai_flow_schedule_limit_skip_seconds` | Gauge | `project`, `schedule` | Age in seconds of the oldest active observed limit hold. Trigger and queued-start holds are tracked separately; the gauge takes the maximum age, not their sum. Zero if no active hold is recorded, including for paused or disabled schedules. |

Visit counters begin at instrumentation, not from a historical backfill. They
commit with the lifecycle timestamps, survive restarts and flow deletion, and
are not incremented by replay. The new exports need no configuration changes.

Failed attempt causes are `limit` (budget or explicit model limit), `harness`
(known runner/harness failure), `validation` (failed check), `ci` (failed or
missing CI verdict), `review` (adverse built-in review outcome), `deploy`
(deploy wait, health or rollback failure), and `other` (including insufficient
evidence). Classification uses the terminal transition or error, not a search
for any earlier adverse result; reporting-only terminal steps without a typed
cause may be `other`. Non-failures use `none`. For databases upgraded in place,
only the last still-terminal generation can be backfilled; historical failures
without typed attribution are `other`.

Agent and LLM limit stops record their specific kind in the visit's
`outputs.limit`. The engine records `terminal_cause` with the run's terminal
state and clears it on resume. A failed run is exempt from story-map card
attempt accounting only if this cause is `quota_exhausted`. Legacy failures
without a recorded cause count normally, even if their visits or error text
mention quota. The metrics still group specific limit kinds under `limit`.

A direct-upstream pod's quota report holds its pinned upstream until the earlier
of the reported reset and one hour after the control plane receives it. A
second report from a distinct visit on that upstream can confirm the hold only
while both reports are still live. Confirmation uses the earlier bounded reset.
A visit cannot renew its report or corroborate another one by replaying it, even
after a restart. Provider-owned quota signals and each run's own limit policy
are unchanged. On upgrade, saved holds without source information are capped
at one hour from startup or their original reset, whichever comes first. The
cap is saved so restarts do not renew the hold. These older holds do not count
as corroboration.

The scheduler persists the first observation of a quota hold or configured
active-run, open-task or open-PR limit. Retrying an unchanged hold preserves
its start time; an observed clearance, a different blocker, pause, disable or
removal ends it. A manual forced trigger bypasses guards: it supplies neither
proof of a limit nor proof of clearance. Queued starts measure only eligible
non-forced tasks blocked by their schedule. No-ready-work, infrastructure
errors, pacing-only slowdowns and retry delays do not start a limit hold.
Existing holds are based on the last observation, not an assertion that a
provider was continuously reachable or that a guard stayed blocked between
checks. Scraping does not run guard checks or trigger work.

### Product reconciliation and coverage

The trailing-seven-day gauge is a provisional current-state signal, **not
seven-day retention**. The product measure counts distinct card- or
ledger-linked verified PRs in the week their merge-plus-seven-day checkpoints
mature (equivalently, a merge-week cohort evaluated after maturity). It needs
positive evidence the change is live, healthy and unreverted at day seven, and
no known intervening undo. A younger live release has not qualified; unknown
is not healthy. The gauge does not require card or ledger linkage and does not
collect day-seven checkpoint evidence, so it does not publish the product
retention count. A superseded merge qualifies for the gauge only if the current
artifact has positive version and health evidence and recorded first-parent
links connect it back to that merge on the same target. The scrape does not
query GitHub to fill gaps in the chain or detect unrecorded undo.

Release families use recorded action evidence, not a full GitHub or production
inventory. They can miss external merges, out-of-band deploys, rollbacks/reverts,
or an action completed remotely before its result was persisted. Flow deletion
retains normalized release evidence in SQLite in the same transaction that
removes the history; scrapes deduplicate it with evidence from remaining visits.
This cannot recover history deleted before archival was introduced. Stored finish
and token counters are also retained. Legacy merge timestamps and repository
attribution are best effort where the original record lacks them. The gauge does
not continuously probe production or prove the absence of out-of-band undo.

### PromQL for the north star and guardrails

These examples cover the goal and guardrails in [product/README.md](../product/README.md).
They assume one scrape target per control plane. If project names overlap
across installations, scope the selectors to one installation before grouping
by `project`. `increase(...[7d])` estimates counter growth over the same rolling
seven-day scrape window, not an exact calendar-week event count. It needs at
least two samples per series, can extrapolate fractional counts, and cannot
recover increments before the first sample of a new series. A release action
shows up when its evidence becomes visible in a scrape, not as a sample dated
at the GitHub event time.

On a successful scrape, project-only series are emitted for every configured
project, even at zero. The two run outcome families (`ai_flow_finished_runs_total`
and `ai_flow_runs`) emit only recorded label combinations; an unseen outcome or
cause has no series, not a preinitialized zero. The hold gauge has one series per
configured schedule. Check scrape health (`up`) and configuration before treating
missing results as inactivity; a failed scrape or removed project is not a zero.

#### North star: verified changes that stayed shipped

**Proxy: recent merges still live and healthy in the recorded evidence.** Read
the gauge directly; it already has a seven-day merge window. Do not apply
`increase` or sum samples over time.

```promql
ai_flow_shipped_changes_7d
```

This can include a merge that is less than seven days old. It cannot prove
card or ledger linkage, day-seven retention, or whether a superseding artifact
with missing ancestry records still contains the change. A zero means no
qualifying merges in the recorded evidence, not proof nothing shipped.

#### Harm: release-caused incidents and false undo

**Proxy: recorded undo activity.** Review successful rollback workflows and
linked merged source reverts separately over the same window:

```promql
increase(ai_flow_rollbacks_total[7d])
```

```promql
increase(ai_flow_source_reverts_total[7d])
```

One release can produce both actions, so adding them does not count incidents
or affected releases. Neither a rollback nor a revert proves that the release
caused an incident or that undo was unwarranted. The two zero targets require
incident and false-undo attribution outside this export.

#### Waste: non-delivery and tokens per shipped change

**Proxy: failed or canceled attempts**, grouped by outcome and cause (for
example, `cause="limit"` or `cause="harness"` for failed attempts):

```promql
sum by (project, outcome, cause) (
  increase(ai_flow_finished_runs_total{outcome=~"failed|canceled"}[7d])
)
```

A failed or canceled attempt may already have delivered something, and a
successful one may leave an unmerged draft, duplicate work, or no useful
change. This does not count distinct runs that shipped nothing; resumed runs
can contribute multiple finishes. A missing group is not a measured zero.

**Proxy: gross recorded run tokens per first verified shipment.** Count tokens
when usage is recorded and shipments when first verified, over the same window
and per project:

```promql
sum by (project) (increase(ai_flow_run_tokens_total[7d]))
/
(sum by (project) (increase(ai_flow_verified_shipments_total[7d])) > 0)
```

The numerator includes failed work and work still in progress. The denominator
counts verification, not raw merges or retained changes, and can include work
whose tokens were spent before the window. This is a period-level efficiency
proxy, not the cost of the specific PRs that verified or the cost per change
still shipped at day seven. Use `ai_flow_run_uncached_tokens_total` instead for
an uncached-input-plus-output view. Do not divide a weekly token increase by the
point-in-time `ai_flow_shipped_changes_7d` gauge: the populations and time anchors
differ. The `> 0` comparison filters out zero denominators without changing
positive values. No shipment increase, too few samples on either side, or
no matching project yields no ratio, not zero tokens per shipment. Show spend and
shipment increases separately to distinguish spending without verification from
missing data.

#### Stalls: blocked schedule hours

**Proxy: current age of an observed limit hold**, in hours per project and
schedule. This is an instant query, with no additional time window:

```promql
ai_flow_schedule_limit_skip_seconds / 3600
```

It does not count cumulative blocked hours, infrastructure stalls, or whether
the cause was fixed or surfaced. A zero means no aged active hold was observed,
not that the schedule is making progress. An absent schedule series does not
mean the hold cleared.

#### Human interventions: manual merges, closures, re-queues, rollbacks or fixes

**Proxy for follow-up only: recorded source undo activity.** Use this to flag
projects whose revert history is worth checking against audit records:

```promql
increase(ai_flow_source_reverts_total[7d])
```

This series can include autonomous actions and can miss manual work done outside
a recorded flow. It cannot tell who acted, whether a person had to intervene,
or how often any kind of intervention occurred. Even a zero does not establish
that no one intervened. Counting interventions requires separate actor and
action evidence.

## Verification and rollout

Local checks:

```sh
go test ./...
go test -race ./...
go vet ./...
make helm-check
make test-templates
# In web/:
npm ci
npx playwright install chromium
npm test
npm run build
```

For an already installed Chromium, set
`PLAYWRIGHT_CHROMIUM_EXECUTABLE=/path/to/chromium` when running `npm test`.
Browser tests exercise the actual UI at desktop/mobile sizes with deterministic
mock API responses. Go regressions use temporary databases, fake launchers and
local HTTP servers, including restart/uncertain-delivery cases.

Live Kubernetes Job retry/cleanup, real Git/LLM/MCP/S3 integration, and real-model
evaluation scores need deployment-level verification. The evaluation fixtures
are synthetic; see [EVALUATIONS.md](EVALUATIONS.md) for capturing and scoring real
runs. CI is defined in `.github/workflows/ci.yml`; a hosted Actions run happens
only after the changes are pushed.

### Focused audit-budget fixture

From the repository root, run:

```sh
python3 scripts/verify_audit_budget.py
```

Use a POSIX runner with Python 3, Go 1.26.0 or newer on `PATH`, writable Go
caches and temporary space, and loopback HTTP support. Dependencies must be in
the Go module cache or reachable through the public Go module proxy and checksum
database. The verifier uses the installed toolchain without downloading a new
one. The fixture uses local doubles only: no live provider, provider credentials,
or cluster is needed.

The verifier runs only `github.com/mauza/ai-flow/internal/runner` with
`-run '^TestAuditInputBudgetRetryBoundary$'` and `-count=1`. One three-minute
wall-clock budget covers the version check, dependency resolution, build, test,
and timeout cleanup. On timeout the verifier kills the subprocess group. The
result line records the package, test, Go version (if known), and status.

| Exit | Meaning |
| --- | --- |
| `0` | Go succeeded and explicitly reported the named fixture passed. |
| `1` | Verification failed: Go could not run, the build or test failed, or no explicit fixture pass was reported (including skips and zero matches). |
| `77` | Go is missing from `PATH`. The environment is the blocker; no fixture ran. |
| `124` | The verification timed out; this is not a fixture failure. |
