# Node catalog

`deploy/config/catalog.yaml` provides 40 reusable primitives. They use six of the
node types: `llm`, `agent`, `check`, `gate`, `switch`, and `action`. `parallel` and
`join` are structure rather than presets: wrap independent read-only presets (checks,
reviews, investigations) in a parallel node to run them at once; see
[SPEC §4.1.1](SPEC.md#411-parallel-branches).
Pick the few steps needed for a task; a catalog is a menu, not a mandatory pipeline.

## Selection guide

| Category | Presets | Use for |
| --- | --- | --- |
| Discovery | `product-check`, `triage`, `repo-map`, `investigate-bug`, `dependency-audit` | Validate user value and surface product questions, clarify the task, locate code/commands, reproduce failures, inventory dependencies. |
| Planning | `acceptance-criteria`, `implementation-plan`, `test-plan`, `compare-approaches` | Turn supplied evidence into bounded decisions and testable work. |
| Implementation | `implement`, `write-failing-test`, `fix-tests`, `address-review`, `refactor`, `update-docs` | Focused repository edits with evidence. Requires the project repo's write grant. |
| Review | `code-review`, `security-review`, `test-review`, `user-value-review` | Judge the supplied diff and context for correctness, security, tests, and user-story value; route actionable findings back to edits or a human gate. |
| Verification | `go-test`, `python-unittest`, `npm-test`, `npm-build`, `json-check`, `custom-check` | Execute deterministic commands in a compatible runtime. |
| Control | `human-decision`, `has-changes`, `large-change` | Optional human decisions or deterministic routing on the cumulative branch diff. |
| Delivery | `summarize-change`, `release-notes`, `open-pull-request`, `comment-task` | Prepare evidence-based text, then publish through existing actions when appropriate. |
| Release | `ci-checks`, `local-stack-test`, `qa-test`, `deploy`, `update-branch`, `wait-for-deploy` | Verify in CI and locally (QA exercises the app), then ship by merging. |
| Operations | `monitor-deploy`, `rollback-release`, `wait-for-rollback`, `deploy-triage`, `revert-deploy` | Soak production on health queries; on degradation restore the previous release, diagnose and revert. |

## Release: ship on merge, watch, roll back

A project ships to production by merging into its `deploy.branch` (its CI/CD
builds and rolls out that branch). Declare it in the Project:

```yaml
deploy:
  branch: main
  url: https://games.example            # probed during the soak (2xx)
  versions:                             # all must report the merged commit
    - { url: https://games.example/api/version, field: commit }
  health:                               # PromQL against Environment metrics.url
    - { name: 5xx rate, query: 'sum(rate(traefik_service_requests_total{service=~"games.*",code=~"5.."}[5m])) or vector(0)', max: 0.05 }
    - { name: restarts, query: 'sum(increase(kube_pod_container_status_restarts_total{namespace="games"}[10m]))', max: 0 }
  rollback: { workflow: rollback.yml }  # optional fast rollback (below)
  argocd_app: games                     # optional: refresh this Argo CD app while waiting
```

The release pipeline, in catalog terms:

```
work → (unit tests ‖ lint ‖ local-stack-test ‖ qa-test) → open-pull-request → ci-checks
  → deploy → wait-for-deploy → monitor-deploy → healthy: $success
    conflict: update-branch → ci-checks → deploy
                                              → degraded: [rollback-release → wait-for-rollback →]
                                                deploy-triage → revert-deploy
                                                → open-pull-request → ci-checks → deploy → $fail
```

- `ci-checks` (`wait_for_checks`) polls one commit SHA per visit, defaulting to
  the run branch head at the first poll. `none` includes a reason: an observed
  CI-skip directive with no checks, or no checks or statuses within `settle`
  (default 2m). A pass from a visit configured with a `checks` filter is not
  enough to authorize a merge.
- `deploy` (`merge_pull_request`) merges at the PR head with a merge commit, so
  `revert-deploy` can revert it and push the run branch as a fast-forward. It
  waits (up to 90 minutes) while another run of the project has merged and is
  still verifying that release, so two releases never soak at once. A PR behind
  its base (CI tested an older base) reports `conflict`, so it is updated and
  re-tested before merging. If the run attempted CI, its latest CI visit must
  have passed on the current head without a filter.
- `update-branch` handles `deploy`'s `conflict` (other work merged first): it
  merges `origin/<base>` (already current in the pod's clone, no fetch needed),
  resolves conflicts keeping both sides, and goes back through `ci-checks`.
- `wait-for-deploy` polls `deploy.versions` until every endpoint reports the merged
  commit; `monitor-deploy` (`check_health`) then soaks: a check failing on two
  consecutive polls is degraded; query errors are inconclusive (a metrics outage
  ends in `timeout`, not a rollback). Write queries where no data means healthy.
- `wait-for-deploy` and `wait-for-rollback` also have an optional `unreachable`
  outcome (route it to use it; unrouted, the node has only `deployed` and `timeout`
  as before): no version endpoint gave any HTTP answer for the whole wait. The
  probes cannot tell an outside outage from a release that stops every instance
  starting, so route it to another `wait-for-deploy` (bounded by
  `max_visits`) and then a report of the observed facts, never to `rollback-release` or `revert-deploy`.
  `deploy-triage` has an optional `infrastructure` outcome for the same conclusion
  (previous release also down, connection-level errors, a diff that cannot affect
  startup); route it to the report.
- `revert-deploy` reads `run.merged_sha` (the run's latest merge) and `run.base`
  through `$AI_FLOW_INPUT_*`; give it the repo write grant.
- `rollback-release` (`rollback_deploy`) is the fast path when the project sets
  `deploy.rollback`: it dispatches that GitHub Actions workflow on the deploy
  branch with input `sha` (the bad release) and waits for it. The workflow must
  make the previous release's build current again without rebuilding (web-games
  deletes the bad build's registry tags, so Image Updater falls back to the
  previous one). `wait-for-rollback` confirms each endpoint reports the version observed before the merge.
  If a baseline is missing, confirmation fails. `run.previous_sha` remains the merge's first parent. The source revert still follows, so `main` matches production.
- With `deploy.argocd_app`, `wait_for_deploy` sets Argo CD's refresh annotation on
  that Application each poll, so a write-back rolls out in seconds instead of at
  Argo's next git poll. The server's service account needs get/patch on that
  Application.

When merging deploys, the validator rejects a flow in which any merge can be
reached without a passing `ci-checks` after the last repo-writing step, or in which
the run can succeed after a merge without `wait-for-deploy` and then a healthy
`monitor-deploy`. Projects without `deploy` (or whose flows target another base)
merge without these rules.

The original four names and output fields remain available: `triage.questions`,
`implement.summary_of_change`, `write-failing-test.test_name/evidence`, and
`code-review.comments`. New presets declare their exact outputs and outcomes in
the catalog and overview API; the planner sees typed outputs and selection cues.

## Metadata and API

A `config.Preset` embeds `flow.Node` and adds optional discovery metadata:

```yaml
category: verification             # string
when_to_use: A Go module needs tests. # string
requires:                          # []string: capability/precondition hints
  - agent-go with a compatible Go version
min_size: medium                   # model-size hint for llm/agent, when applicable
```

`requires` and `min_size` are guidance, not capability enforcement or automatic
setup. They do not grant access, install tools, or add fields to `flow.Node`.
Existing catalogs without the new metadata still load.

`GET /api/overview` returns each preset with these fields:

```text
name, type, description, category, when_to_use, min_size: string
requires: string[]                  # [] when absent
outcomes: string[]
outputs: map[string]outputType | null
definition: flow.Node               # full raw preset node, not resolved defaults
```

Output types use the existing shorthand (`string`, `integer`, `number`, `bool`,
`[string]`) or supported JSON Schema maps. Model results contain `outcome`,
`summary`, and `outputs`; all declared output fields belong in `outputs`, including
empty arrays/strings when appropriate. Checks actually emit `exit_code: integer`
and `log_tail: string`. A check may also declare
`outputs` and write them as one JSON object to the file named by `$AI_FLOW_OUTPUTS`,
e.g. `go test -json ./... | ./summarize > "$AI_FLOW_OUTPUTS"` producing
`{"failed": 2, "failing": ["TestSlug"]}`. Fields are type-checked against the
declaration; an undeclared field, a wrong type or a file that is not a JSON object
fails the step. No file means no structured outputs, so a command that fails early
still routes by its exit code. PR creation emits `url: string` and `number: integer`.
Gates, switches, and task comments declare no extra output payload.

The planner menu includes category, when-to-use, requirements, output types,
outcomes, visit bounds, and executable check/switch/action settings. Full model
prompts stay in the catalog to keep planning context compact.

## Compose and configure

Reference `uses: preset/<name>`. Set a model on `llm`/`agent` nodes, grant
`<project-repo>:write` for edits, and route **every** outcome in `next`.
Node settings override preset settings. Maps/lists such as `with`, `inputs`,
`outputs`, and `cases` are replaced as a whole, not merged.

```yaml
spec:
  start: implement
  nodes:
    implement:
      uses: preset/implement
      model: gpt-6.1-sol
      grants: [repo/ai-flow-sandbox:write]
      max_visits: 3
      on_exhausted: $fail
      next: {done: test, stuck: $fail}
    test:
      uses: preset/python-unittest
      next: {pass: review, fail: implement}
    review:
      uses: preset/code-review
      model: gpt-6-luna
      next: {approve: $success, changes: implement}
```

This fragment assumes the sandbox project. For other repos, select the appropriate
check/runtime and change the grant. Add delivery only if the task calls for it.
For non-adjacent evidence, bind explicit inputs, e.g.
`inputs: {review: '${{ nodes.review.outputs.comments }}'}`. A generated PR body can
be wired with a complete map:
`with: {title: '${{ nodes.summary.outputs.title }}', body: '${{ nodes.summary.outputs.body }}', draft: false}`.

## Optional QA gaps

`qa-test` keeps `[passed, defects, blocked]` by default. For optional QA, explicitly
add `blocked_harness` to `outcomes` and `next`, and override `outputs` with
`{ defects: [string], tested: [string], not_verified: string }`. Use it only when
the app starts and a demonstrated limitation of the test tool prevents a scenario
from being exercised. A startup failure is `blocked` unless it is a reproduced
app defect; defects and failed required checks still take precedence. If required
checks and reviews pass, include the `not_verified` bullets under **Not verified**
in normal delivery and keep the usual CI gates. See the
[release pipeline example](../examples/templates/release-pipeline.yaml).

## Runtime constraints

- **Models:** `llm` has no tools; repository discovery belongs in an `agent`.
  Choose the smallest sufficient configured model for each step; the catalog's
  `size`, `tool_use`, `cost` and `context_tokens` are selection hints, not
  performance claims. No model fallback is configured by default.
- **Images:** `agent-base` includes bash, git, ripgrep, Python 3, Node 22/npm,
  jq, and curl. `agent-go` adds Go 1.26 in the checked-in Dockerfile. Projects
  needing a newer Go version (including ai-flow itself) need a compatible runtime
  or explicitly configured toolchain setup. `agent-web` is `agent-go` plus headless Chromium,
  playwright-core and `browse` (load a page at phone size, tap, click, press keys,
  print console/page errors, save screenshots) for QA of web UIs. No image implies
  project dependencies. `browse` keeps one page per runner step: repeat the same
  URL to continue input, use `--reload` to reload, and use `--close` to reset the
  session early. Outside the runner it is one-shot unless `BROWSE_SESSION_DIR`
  points to a private directory for the session.
- **Isolation:** each pod gets a fresh checkout. Uncommitted files and dependency
  installs do not persist to the next node. Only granted repository changes are
  committed. Install dependencies within the same check's `run`, or provide them
  in its runtime; package downloads/services need permitted connectivity.
- **Shell:** checks run `bash -o pipefail -c` from the repo with `CI=true` and
  `NO_COLOR=1`, using a filtered environment. There is no implicit `set -e`.
  Use `&&` or `set -e` for setup plus verification; do not interpolate untrusted
  task/model text into shell commands. `run` is a literal command, not a template.
- **Checks:** `go-test` runs `go test -count=1 ./...`; inspect whether relevant tests
  actually exist. `python-unittest` uses standard-library discovery and rejects
  zero tests. `npm-test` requires an explicit root `scripts.test` (no implicit
  `test.js` fallback); `npm-build` requires `scripts.build`. Configure non-watch
  scripts and dependencies. `json-check` parses tracked strict JSON, rejects NaN/
  Infinity and an empty file selection, and does not support JSONC.
- **Custom checks:** `custom-check` intentionally has no `run`. Existing flow
  validation rejects it until configured with a real command, such as
  `run: npm ci --no-audit --no-fund && npm run typecheck`, using the right runtime
  and permitted package access. No passing placeholder is supplied.
- **Control:** `has-changes` tests `files_changed > 0`; `large-change` tests
  `files_changed > 10 || lines_changed > 300`. Tune `cases` to the project.
  Neither mandates a human gate. `human-decision` waits for approve/changes/stop
  without an inherited pod timeout; tailor its question to task/project guidance.
- **Bounds:** new edits/reviews default to 3 visits, discovery/planning/model delivery
  to 2, checks to 4, switches to 6, gates to 2, publishing actions to 1;
  exhaustion routes to `$fail`. The original four presets retain caller-configured
  limits; set `max_visits: 3` on `implement` when looping. Raise bounds deliberately for larger workflows.
  Visits and infrastructure retry attempts are different limits.
- **Publishing:** PRs require a GitHub-backed repo, configured control-plane
  credentials, and a pushed run branch. `comment-task` requires a linked task and
  a comment-capable hook; the existing runtime may report done without publishing
  when those are absent. Its default body is a run reference; override it for a
  generated handoff. Action failures are runtime errors, not invented outcomes.

## Verification

`go test ./internal/config ./internal/planner ./internal/server` checks one-node
flows for every preset, real output schemas and CEL contexts, template references,
shell commands on passing/failing/missing-project fixtures, planner contracts and
context size, and overview definitions. Command tests skip if a required local
tool is unavailable. These checks do not contact models, GitHub, or a cluster.

## The project map

Exploration is expensive (a read-only investigation of a mid-size repository
can use millions of tokens), so what it learns is kept. A step that returns
`outputs.project_map` (markdown: architecture, modules and what they own,
commands, conventions, security boundaries, gotchas) and `outputs.map_commit`
(the commit it describes) updates the project's map. Every later agent and llm
step, in this run and later ones, gets the map in its context with that commit,
so it can `git diff --stat <commit>..HEAD` to see what changed instead of
exploring again. `repo-map` declares both outputs and starts from the existing
map. View or reset it at `GET`/`DELETE /api/projects/<project>/project-map`.
