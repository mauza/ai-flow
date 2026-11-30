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
pinned settings. Concurrency admission remains current.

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
returns 503 on collection failure. Labels are configured `project` and
`schedule` names and the fixed enums below. Release identities are internal,
never labels.

| Metric | Type and meaning |
|---|---|
| `ai_flow_finished_runs_total` | Counter of terminal attempts, by `project`, `outcome` (`succeeded`, `failed`, `canceled`) and `cause`. This is lifecycle status, not a delivery verdict. A finish commits with the lifecycle update, once per run and resume generation. Restart/replay is not a new attempt. Explicit resume is. |
| `ai_flow_runs` | Gauge of distinct persisted runs by `project` and current `outcome` (the terminal statuses above plus `queued`, `running`, `waiting`). A resume moves a run out of the terminal bucket without undoing a previous finish. |
| `ai_flow_merged_releases_total` | Counter of recorded confirmed PR merges, including revert PRs and non-deploy merges, deduplicated by project, canonical repository and PR number. Merge SHA and GitHub merge time link release evidence; legacy records without merge time use the earliest recorded completion time. |
| `ai_flow_rollbacks_total` | Counter of successful rollback workflows, deduplicated by project, repository and workflow run ID. Dispatch and workflow failures do not count. Workflow success alone is not proof of restoration. |
| `ai_flow_verified_restorations_total` | Counter of those rollback workflows followed by version probes confirming the recorded previous artifact. This is version verification, not proof that an incident was resolved. |
| `ai_flow_source_reverts_total` | Counter of distinct merged revert PRs on the deploy branch, with linkage to an original merge on the same target. The built-in revert path links the prepared commit to the merged PR head; older visits use the recorded revert preparation, PR opening and confirmed merge of that same PR. Preparing a branch, recording a ledger status, or just merging a second PR is not a completed revert. |
| `ai_flow_verified_shipments_total` | Counter of distinct, non-revert merge PRs with recorded version confirmation for the merged artifact and a positive health soak. These are first verifications, not retention or unique product cards. Later undo does not erase the historical verification. |
| `ai_flow_shipped_changes_7d` | Gauge of distinct merges in the trailing seven days with positive current live and healthy evidence and no recorded revert. It correlates by project, repository, deploy branch and artifact SHA. The window starts at merge time, not at health confirmation or run completion. |
| `ai_flow_run_tokens_total`, `ai_flow_run_uncached_tokens_total` | Counters of gross recorded run input plus output, and input less cached input (floored at zero) plus output, respectively. They include failed work and are charged per recorded usage update, not per finish or resume. Planner and other non-run traffic is excluded. |
| `ai_flow_schedule_limit_skip_seconds` | Gauge of seconds since the oldest active observed limit hold for each configured project/schedule. Zero if there is no observed hold. Trigger and queued-start blockers are tracked separately without adding their durations. |

Failed attempt causes are `limit` (budget or explicit model limit), `harness`
(known runner/harness failure), `validation` (failed check), `ci` (failed or
missing CI verdict), `review` (adverse built-in review outcome), `deploy`
(deploy wait, health or rollback failure), and `other` (including insufficient
evidence). Classification uses the terminal transition or error, not a search
for any earlier adverse result; reporting-only terminal steps without a typed
cause may be `other`. Non-failures use `none`. For databases upgraded in place,
only the last still-terminal generation can be backfilled; historical failures
without typed attribution are `other`.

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
is not healthy. A successor artifact may still contain the change. This
export does not reconstruct commit ancestry or collect checkpoint observations,
so it does not publish the product retention count or count a superseded SHA
as still live on the strength of an old soak.

Release families use surviving recorded action visits, not a full GitHub or
production inventory. They can miss external merges, out-of-band deploys,
rollbacks/reverts, or an action completed remotely before its result was
persisted. Deleting flow history removes its release evidence and can lower
release counters; stored finish and token counters are not derived from that
history on each scrape. Legacy merge timestamps and repository attribution
are best effort where the original record lacks them. The gauge does not
continuously probe production or prove the absence of out-of-band undo.

### Guardrail queries

- **Harm — rollback action proxy**, not caused incidents or false rollback counts:
  `sum by (project) (increase(ai_flow_rollbacks_total[7d]))`.
- **Waste — gross recorded tokens per verified shipment** in the same window,
  including failed work in the numerator, not raw merges in the denominator:
  `increase(ai_flow_run_tokens_total[7d]) / (increase(ai_flow_verified_shipments_total[7d]) > 0)`.
  Failed/canceled attempt rates can supplement this, but cannot identify every
  run that did not deliver useful work.
- **Stalls — active observed limit hold in hours**:
  `ai_flow_schedule_limit_skip_seconds / 3600`. This is neither total blocked
  hours nor an infrastructure availability measure.
- **Human interventions — source undo action proxy**, not manual interventions:
  `sum by (project) (increase(ai_flow_source_reverts_total[7d]))`. It can flag
  work to review, but does not say a person had to act. Manual actor attribution
  and causal incident/false-undo attribution require separate evidence.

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
