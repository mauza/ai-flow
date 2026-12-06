# Repeat work until a goal is met

Yes: use ordinary nodes and a **back edge**. No loop engine, group node, or shared
mutable variable is needed. A switch repeats work automatically; an optional gate
lets a human choose whether another pass is useful.

## Two complete patterns

| Example | Repeated group | Completion / exhaustion |
| --- | --- | --- |
| [repeat-until-goal.yaml](../examples/loops/repeat-until-goal.yaml) | `work → verify → assess → condition → work` | Success requires a passing check **and** `assess.outputs.goal_met == true`. At most three work visits, then a one-time handoff gate ending in failure. |
| [human-revise-approve.yaml](../examples/loops/human-revise-approve.yaml) | `work → verify → review_gate`; `revise → work` | Passing checks reach human approval. Revise repeats work; stop, timeout, or exhausted work visits fail. At most three work visits. |

Both use actual catalog presets (`implement`, `python-unittest`, `code-review`,
`human-decision`) and the checked-in `sandbox` project. Work uses `gpt-6.1-sol`;
the automated assessor uses a different model, `gpt-6-luna`, so it does not
grade its own work. Before real execution,
provide concrete task criteria and specialize the project, repo write grant,
models, verification command, and runtime for the target repository. Python's
standard-library tests must be discoverable from the repo root; the preset fails
if it discovers none. Dependencies must be available in each fresh check pod.
Ending at `$success` means the stated acceptance path passed, not that a PR was
opened or merged.

Validate offline from the repo root:

```sh
go run ./cmd/ai-flow validate -config deploy/config \
  examples/loops/repeat-until-goal.yaml \
  examples/loops/human-revise-approve.yaml

go test ./internal/engine -run 'TestLoop' -v
```

Validation does not contact configured model endpoints or repositories. Engine
tests use synthetic node results and the real persisted state machine, not live
agents. For execution, save the specialized flow through the existing UI/API and
start it with your configured project and task.

## A condition is a result, not a mutable flag

The assessor declares:

```yaml
outputs: { goal_met: bool, remaining: [string] }
```

Each visit returns a structured result such as:

```json
{"outcome":"assessed","summary":"One criterion remains","outputs":{"goal_met":false,"remaining":["Handle empty input"]}}
```

The switch reads it with CEL:

```yaml
cases:
  - when: 'nodes.verify.outcome == "pass" && nodes.assess.outputs.goal_met == true'
    outcome: complete
default: repeat
next: { complete: $success, repeat: work }
```

`nodes.assess.outputs` is the **latest successful visit's persisted output** for
that node; earlier visits remain in history. A later result supersedes the values
seen through that name. `nodes.assess.history` lists **every** successful visit
(`visit`, `outcome`, `summary`, `outputs`), oldest first: read it in a template to
pass all earlier feedback on, or count passes in CEL with
`size(nodes.assess.history)`. Pod steps in a loop also get a *Loop history* context
section listing every pass of each repeated step with its outputs, so a fixer sees
the first review's comments as well as the latest. There is still no assignment,
increment or reset. Skipped producers can leave stale values visible;
these examples rerun verify/assess before every condition evaluation. Accessing
a missing value in CEL can fail the run; do not assume missing means false.
The initial work step uses template fallbacks because no earlier feedback exists.

Use named inputs to carry evidence past a switch or gate: those nodes become the
immediately previous step and do not reproduce the assessor's outputs. The examples
bind the latest findings/check log explicitly on the work node.

**Prefer deterministic evidence.** For "all tests pass," use the check's
`pass`/`fail` transition directly—no LLM assessor needed. Add a structured judgment
only for criteria that need interpretation. The first example combines both:
even `goal_met: true` cannot override a failed check. Model judgment alone is not
proof of implementation correctness. Changing a preset's `outputs` or `outcomes`
replaces that whole contract; the example also changes the assessor prompt to match.

## Bound visits and waiting separately

- `max_visits: 3` permits **three total entries of that node in this run**. It is
  not an iteration-counter variable and does not reset after success, a back edge,
  or a human decision. Returning for a fourth entry follows `on_exhausted` before
  launching work. Infrastructure retry attempts are a separate setting.
- Check every cycle and every preset limit in the repeated group. The examples
  explicitly align work/check/review limits to three so inherited limits do not
  unexpectedly cut a group short.
- A gate alone does **not** guarantee automatic termination. Although graph
  validation allows human-mediated cycles, use a visit bound to limit repetition
  and a timeout to limit each wait. A per-wait timeout is not a total-loop deadline.
- Both examples explicitly set gate `timeout: 24h` and route `timeout: $fail`.
  The catalog's `defaults.timeout: 20m` applies to pod nodes, **not gates**; project
  and flow pod defaults also do not supply gate timeouts. Adding a gate timeout
  creates an effective `timeout` outcome, which must be routed.
- Plan for cumulative waiting: the first example permits one 24h handoff; the
  second permits up to three separate 24h approval waits, plus execution time.
  Set `spec.budget.wall` and `spec.budget.tokens` (or `project.spec.budget.tokens_per_run`)
  to enforce run-wide wall-clock and token ceilings across all visits.

The exhaustion gate is an optional acknowledgment, not a bypass to success or a
way to reset the exhausted node. For fully automatic handling, route exhaustion
directly to `$fail` and remove the unused gate. Likewise, omit human approval
unless task/project guidance calls for it.

## What a human revision means

A gate decision records the selected outcome, who chose it, and an optional
`note` (`outputs.note` on the gate visit), which reaches the next step in its
context and templates. By default, `revise` still counts against `max_visits`;
passing `extend_visits: true` (or checking **Grant +1 loop round** in the UI)
raises the run's visit bound by 1 round (up to +10) so human-directed revisions
do not hit an artificial exhaustion wall.

While a run is active, you can also steer it mid-flight (`POST /api/runs/{id}/steer`,
the run view's **Steer** / **Pause after step** controls, or MCP `steer_run`) to
inject a direction note for subsequent steps or pause cleanly between steps at a
synthetic `$pause` gate without canceling the active step.

## Review budget (project `review`)

A project can say how hard its flows work to find and fix problems:

```yaml
spec:
  review:
    rounds: 10        # every bounded step (fix and review loops) gets at least this many visits
    mode: thorough    # repeat reviews re-check everything and block on any real defect
```

`rounds` raises `max_visits` for bounded nodes participating in cycles when a run
is resolved, without inflating acyclic nodes like `open-pull-request` or `deploy`.
`mode: converge` (the default) tells a review that runs again to block
only on findings still open and acceptance or test failures, so loops end;
`thorough` makes every pass a full review that may find new problems.

## Recurring work (project `schedules`)

A schedule queues work every so often. It has exactly one target: a saved `flow`,
a `task` to plan, or the next ready card of a `storymap`.

```yaml
spec:
  schedules:
    - name: nightly-audit
      every: 24h               # at least 5m
      auto_start: true         # start the planned run without a human
      max_active_runs: 1       # default 1
      max_open_tasks: 3        # default 5
      max_open_prs: 2          # default 2
      task:
        title: Improvement audit
        body: Use template/continuous-audit.
    - name: next-card
      every: 4h
      auto_start: true
      storymap: { map: core, max_attempts: 2 }
```

The limits apply to the whole project:

- `max_active_runs` counts active runs and the tasks that will start their own
  run, including those still being planned.
- `max_open_tasks` counts tasks being planned, queued or running. A task that
  waits for a human to start it does not count.
- `max_open_prs` counts open pull requests from reserved `ai-flow/` branches,
  excluding known forks. If GitHub omits the head repository, the branch
  prefix still counts. If GitHub can't be read, nothing starts.

A trigger that a limit skips, or that fails, is tried again 10 minutes later. If
several schedules are due, the one that ran longest ago goes first. Tasks that an
auto-started run creates with `create_tasks` start under the same schedule, oldest
first, as slots free up. Planning that a restart interrupted is retried once.

A story map schedule picks `todo` cards by release, then journey order, and skips
cards with open questions. A failed card is picked again after another interval,
with the failure in its brief, until `max_attempts`. A canceled card is not.

Pause a schedule on the project's Health & value tab, with
`POST /api/projects/{project}/schedules/{name}/pause`, or with the MCP tool
`pause_schedule`. A paused schedule also holds the tasks it queued. A forced
trigger (`force: true`) ignores the limits and the pause for that one task.

## Improvement ledger

Each project has a ledger of proposed and delivered improvements. Model steps see
it in their context, and `create_tasks` skips what it already covers.

| Status | Meaning |
| --- | --- |
| `proposed` | A task was created for it. |
| `pr_open` | Its run succeeded and the pull request is still open. |
| `shipped` | The pull request was merged, or the run needed none. |
| `rejected` | The pull request was closed without merging, or a human said no. |
| `reverted`, `wont_fix` | Set through the API or MCP. |

The scheduler checks `pr_open` entries every 10 minutes. `create_tasks`
identifies an item by its `key` within the project. The same key can be proposed
again after its task failed or its change was reverted, up to three times. An
audit should therefore name the defect in the key, not repeat its title. Story map
cards are recorded too.

## Self-improvement

ai-flow can improve itself on a schedule. Its failures (engine bugs, quota
exhaustion, invalid planned flows, false rollbacks, approved drafts nobody merges)
show only when runs are read across all projects, so:

1. Link the control plane's own repository as a project.
2. Give it a daily schedule whose `task` asks for the fleet evidence, and use the
   `continuous-audit` template for the work:

   ```yaml
   spec:
     schedules:
       - name: self-audit
         every: 24h
         auto_start: true
         task:
           title: Fix the top root causes in ai-flow
           body: Use template/continuous-audit on the evidence below.
           evidence: fleet      # the only value
           window: 7d           # default 7d, 1h to 90d
   ```

   Each trigger appends `## Fleet evidence (7d)` to the task body, because a step
   pod cannot query the control plane. It covers all projects, worst first, in
   about 12 KB (it trims the lowest-impact items and says so): failed runs grouped
   by cause (limit and quota failures apart), runs that succeeded but sit at an
   open PR, rollbacks and reverts, held or skipped schedules, open `ai-flow/` pull
   requests (age, draft, conflicts, checks), attention items, quota per upstream,
   and each project's newest changelog headline. `GET /api/fleet/evidence?window=7d`
   returns the same markdown.
3. Optionally let improvement proposals apply themselves:

   ```yaml
   improvement:
     auto_apply: true               # default off
     auto_apply_max_per_day: 1      # across the install, default 1
   ```

   A newly drafted proposal is applied at once as author `auto`. A conflict or a
   failed validation leaves it pending, as without the setting, and is logged. Each
   automatic apply queues a `shipped` ledger entry for its target and evidence
   projects, with the proposal ID and before/after hashes. The queue record,
   config edit and proposal decision commit together. If delivery fails, the
   scheduler retries at startup and on its minute tick without reapplying the
   config. Delivery is recorded once per proposal, even if the process stops
   before acknowledging it.

   For planner guidance and preset prompt edits, the same transaction also saves
   the tested edit and the last two eligible graded runs on the prior prompt.
   The candidate window takes the first two eligible graded runs that pinned the
   edited prompt at planning or run creation. Preset attribution also requires
   the runner to have exchanged for the prompt, not just a recorded visit.
   Regrading updates the evidence without moving a run's original grading order;
   runs still need a current eligible grade. Unreported token usage stays
   unknown. A second automatic edit to that target
   waits while its comparison is pending. An owner edit to the target supersedes
   the comparison without discarding its baseline.

   The scheduler evaluates comparisons at startup and during ledger
   reconciliation. A lower success rate, higher incidence of the targeted
   failure, or higher mean tokens per graded run calls for a revert; ties and
   gains are kept only if no metric regressed. Both cohorts must have two runs
   with known usage. A short candidate window stays pending; a short frozen
   baseline or missing usage is reported as insufficient evidence. Neither
   insufficient evidence nor a superseding edit counts as a keep or revert.
   A revert changes only the prompt field, checks the tested revision, and
   uses the normal config validation and active-run guard. Cohort sizes,
   before/after metrics, decision reasons and changelog facts survive restarts.

   Rolling back to a binary without this queue leaves the applied config,
   decisions and delivered entries readable. Pending deliveries stay in the
   database until a binary that supports the queue runs again.

The project's `product/README.md` north star (Mission, Vision, Goal, Principles) is
injected into every step. It is what keeps the pass anchored: state there what
"better" means for the control plane, or the audit fixes whatever is loudest.

## Quality baselines (`ratchet`)

A check can compare numeric outputs with the project's best value so far:

```yaml
    test:
      type: check
      run: make test-report    # writes {"test_count": 412, "lint_warnings": 3} to $AI_FLOW_OUTPUTS
      outputs: { test_count: integer, lint_warnings: integer }
      ratchet: { test_count: min, lint_warnings: max }
      outcomes: [pass, fail, regressed]
      next: { pass: open_pr, fail: fix, regressed: fix }
```

`min` values may not fall and `max` values may not rise. A regression changes
`pass` to `regressed` if the check declares that outcome, otherwise to `fail`. A
better value becomes the baseline when the run succeeds.

## Work queue: one finding per visit

When an audit or review returns several separate findings, `fix-next-finding`
fixes one per visit (a fresh session, its own test and commit) and reports
`remaining`; a switch loops back while any remain, then verification runs once:

```yaml
    fix:
      uses: preset/fix-next-finding
      next: { fixed: queue, rebutted: queue, stuck: $fail }
    queue:
      type: switch
      cases:
        - when: 'nodes.fix.outputs.remaining > 0'
          outcome: more
      default: done
      next: { more: fix, done: verify }
```

## Releases without a person

A project with a `deploy` config can merge, deploy and roll back on its own. These
settings are rules of the engine, so a flow cannot plan around them:

```yaml
spec:
  review:
    required: true               # an approving review before any merge
  deploy:
    branch: main
    pipeline: [test, release]    # only these CI jobs mean "no release was built"
    probes:                      # pages check_health requires, from the control plane
      - { url: "https://example.org/", contains: "<title>Example" }
    protected: [".github/**"]    # never merged by ai-flow
    rollback: { workflow: rollback.yml }
  notify:
    summaries: true
    digest: { at: "08:00", tz: America/Denver }
```

- `review.required`: after the last step that wrote code, a catalog preset of
  category `review` must have approved, on a model none of the authors used, and no
  review of that code may have ended otherwise. Merging or reverting the base
  branch does not need a new review. Otherwise the merge returns `blocked`.
- `deploy.protected`: a pull request that touches these paths returns `blocked`, and
  a person merges it. Protect the files that check the agents' work.
- `deploy.probes`: `check_health` fetches each page on every poll, and a page that
  fails or lacks its text for longer than the sustain window is a violation. Probe
  from here, not from a step: run pods may not reach a site in their own cluster.
- `deploy.pipeline`: without it, any failed job on the merged commit ends
  `wait_for_deploy`, which a flow answers with a rollback.
- `wait_for_deploy` tells a bad release from an outage. `timeout` means endpoints
  answered but never with the new commit (or answered unhealthy). A node that also
  declares `unreachable` gets it when no version endpoint gave any HTTP answer
  during the whole wait (connection refused, DNS, deadline); the last errors are in
  its summary and `outputs.log_tail`. Nodes that do not declare it keep getting
  `timeout`. Silence cannot tell an outside outage from a release that stops every
  instance starting, so never route `unreachable` to a rollback or a source revert:
  probe again a bounded number of times (production may recover and the normal
  `deployed` then `check_health` path continues), then report what was observed
  (which probes never answered, whether a rollback ran, whether the previous release
  was also unreachable, release health unconfirmed, nothing reverted) and "check
  production", and end in `$fail`. The run then counts as "check production" below, since the merged
  release is neither healthy nor undone. `wait-for-rollback` unreachable (the previous
  release cannot be reached either) and `deploy-triage` answering `infrastructure`
  take the same report path. The `release-pipeline` template wires this.

A project can also list workflows that flows may start, such as a mobile build:

```yaml
spec:
  workflows:
    testflight:
      file: ios-testflight.yml
      description: Builds the iOS app and uploads it to TestFlight.
      note: changelog            # the workflow input that gets with.note
```

`run_workflow` starts a listed workflow on the base branch, so it only ever runs
merged code, and waits for it. Workflows that are not listed can't be started.

The release rules in [SPEC.md](SPEC.md) still apply: CI must pass on the exact
commit, and a run only succeeds once `check_health` reports the release healthy.

`notify.summaries` replaces the `succeeded` and `failed` events with a short text
about the result: shipped, rolled back, did not ship, a pull request that waits,
or "check production" when a merged release is neither healthy nor undone. Runs
that ship nothing appear only in the digest. `notify.digest` sends one summary a
day, unless nothing happened and nothing waits. `notify.events` overrides the
environment's events for the project.

### A control plane releasing itself

A project can be ai-flow itself. Point `deploy.versions` at the control plane's open
version endpoint, which reports the full commit (a short sha in the merge outcome still
matches):

```yaml
spec:
  deploy:
    versions: [{ url: "http://ai-flow:8080/api/version", field: commit }]
    rollback: { workflow: rollback.yml }
```

The repository's CI publishes the images on every push to `main` (set the repository
variable `IMAGE_REGISTRY` and the secrets `REGISTRY_USERNAME` and `REGISTRY_PASSWORD`),
the deployment follows the newest timestamp tag (for example Argo CD Image Updater with
the newest-build strategy), and `rollback.yml` (variables `HARBOR_API` and
`HARBOR_PROJECT`) untags a bad release so the deployment falls back. Runtime images that
end in `${AI_FLOW_IMAGE_TAG}` move with the control plane, and catalog defaults ship in
that same binary. For scheduler and visit-progress checks,
see the [self-soak example](../examples/self-soak/) for the tested queries and
how to bootstrap, activate, verify, and reverse them.

What to expect:

- The restart interrupts planning in flight (retried once). Agent steps survive it, and
  the run resumes from the database.
- A change to the snapshot fingerprint format fails active runs with configuration
  drift. Say so in the pull request, and ship it when no run is active.
- A release that breaks the control plane cannot roll itself back. Run an external
  watchdog with this contract: when the control plane has been unavailable (`/healthz`
  or `/api/version` failing) for N minutes after a new tag appeared, untag that tag (the
  same call as `rollback.yml`) so the deployment falls back to the previous release. It
  must run outside the cluster's control plane, and N must exceed a normal restart.

### Catalog adoption and rollback

- Before adopting, take a verified database backup and keep the deployment config
  revision. Start the first catalog-aware binary with the existing files. With no
  `config/embedded/catalog` key, it records the running release as its first baseline.
  File entries identical to that release are tracked as copies. Older copies it cannot
  identify are kept as overrides; review them before removing any. Existing Settings
  edits and deliberate file overrides do not have to be re-entered.
- Once the first baseline is recorded and entries meant to follow releases are either
  recognized copies or absent from the deployment Catalog, stop syncing the repository
  catalog into the deployment for those entries. Keep environment, projects,
  site-specific overrides, and any image pins that do not follow the release tag under
  deployment management. Check startup logs and Settings (`files_error`) after adoption.
  Fix invalid config or restore unreadable ownership metadata from backup rather than
  deleting the keys to force adoption. A rejected merge leaves the last good baselines
  available for retry.
- Rolling back between catalog-aware binaries restores the target binary's defaults
  for release-owned entries, even with unchanged copies in the files. It does not
  undo deployment edits or Settings edits. A pre-adoption binary cannot reconcile the
  embedded baseline: keep its complete deployment Catalog available and explicitly
  restore the intended catalog values (or use the pre-adoption backup, which also
  reverts newer database state). Do not assume switching only the image restores the
  catalog on that older binary.
- Saved flow and snapshot formats are unchanged; real changes to live dependencies can
  still cause configuration drift for active runs. Check those dependencies before a
  release or rollback.
