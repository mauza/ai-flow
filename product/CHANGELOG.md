# Changelog

<!-- Written by ai-flow from its own records, newest entry first. Do not edit by hand: the whole file is regenerated. -->

## 2026-12-21 to 2026-12-27

This period shipped six linked changes that enforce and verify audit model-call and cumulative input-token limits across continuous and scheduled execution paths. That advances the north star by making self-improvement work more bounded and reducing quota waste, with tests checking that configured limits survive dispatch. The record also shows repeated investigation stalls and one repair blocked because evidence does not cover the required trace path. The biggest problem to fix next is that audit handoff and trace-identity work: current evidence is insufficient to establish the end-to-end behavior, and bounded attempts have stalled.

### Shipped

- [Enforce a cumulative input-token budget for audit investigations](https://github.com/mauza/ai-flow/pull/104) (card self-improvement/enforce-audit-investigation-input-token-budget)
- [Verify continuous audits stop at their configured model-call limit](https://github.com/mauza/ai-flow/pull/105) (card self-improvement/verify-continuous-audit-call-limit)
- [Verify scheduled continuous audits enforce the configured input-token limit](https://github.com/mauza/ai-flow/pull/106) (card self-improvement/verify-continuous-audit-input-limit)
- [Guard embedded continuous-audit dispatch limits](https://github.com/mauza/ai-flow/pull/107) (card self-improvement/guard-continuous-audit-configured-limits)
- [Verify configured audit limits survive the scheduled execution path](https://github.com/mauza/ai-flow/pull/108) (card self-improvement/verify-scheduled-audit-limit-wiring)
- [Guard embedded scheduled audit trace dispatch limits](https://github.com/mauza/ai-flow/pull/109) (card self-improvement/guard-scheduled-audit-trace-limits)

### Failed runs, by cause

- inspect_contract: budget_exceeded: model-call limit # reached (1 run(s): r-5b28b9d535)
- inspect_contract: budget_exceeded: request exceeds remaining input-token budget (limit #) (2 run(s): r-ef9d3f0224, r-cf9ff6f08c)
- locate_evidence## → blocked: Searched only for r-# and traced its persistence schema; the ID occurs only in its task card, with no DB/fixt… (truncated) (1 run(s): r-e49cb6996a)
- locate_evidence: budget_exceeded: model-call limit # reached (1 run(s): r-f69c0ca44d)
- locate_trace: budget_exceeded: model-call limit # reached (1 run(s): r-4eb24191ad)
- repair## → stuck: Both reviews found the same blocking gap: the fixture verifies `sweep_audit`, but there is no evidence that it is the tr… (truncated) (1 run(s): r-f9c2ba009c)
- trace_route: budget_exceeded: model-call limit # reached (1 run(s): r-813ebf5d10)

### Stalled schedules (state when written)

- hone-storymaps: No changes. The remaining audit handoff and trace-identity work is explicitly blocked after repeated bounded attempts, and the supplied evidence does not establ… (truncated)
- storymap-self-improvement: no ready todo user tasks in storymap

### Improvement ledger

- [applied] Check regression tests against the exact acceptance requirements: In r-46c8340ef2, tests omitted the required card-restoration assertions; in r-2566cdb3a6, cancellation occurred before selection rather than during it; in r-a4eee60ad6, reconstructed fixtures substituted for required archived source pages. These runs share a mismatch between the required test scenar… (truncated) (proposal imp-46b29f0e77 on preset:implement, hash 90d8ba33f0 -> 3b4513fe92)
- [insufficient evidence] Check regression tests against the exact acceptance requirements: frozen baseline has too few graded runs (proposal imp-46b29f0e77: graded runs 0 -> 0 (need 2 per cohort); success rate unknown -> unknown; targeted failure rate (tests-miss-required-scenarios) unknown -> unknown; mean tokens per graded run unknown -> unknown (usage known for 0 -> 0))
- [shipped] Guard embedded scheduled audit trace dispatch limits https://github.com/mauza/ai-flow/pull/109
- [shipped] Verify configured audit limits survive the scheduled execution path https://github.com/mauza/ai-flow/pull/108
- [shipped] Guard embedded continuous-audit dispatch limits https://github.com/mauza/ai-flow/pull/107
- [shipped] Verify scheduled continuous audits enforce the configured input-token limit https://github.com/mauza/ai-flow/pull/106
- [shipped] Verify continuous audits stop at their configured model-call limit https://github.com/mauza/ai-flow/pull/105
- [shipped] Enforce a cumulative input-token budget for audit investigations https://github.com/mauza/ai-flow/pull/104

## 2026-12-14 to 2026-12-20

This period focused on making self-audits safer and less wasteful: the shipped changes measure and bound audit context, reserve and account for input-token budgets across dispatches and retries, and report overruns honestly. That advances ai-flow’s goal of shipping verified improvements while reducing quota waste and preventing unbounded work. The next problem to fix is the recurring audit budget overruns shown in failed runs, by verifying that the new dispatch and accounting safeguards stop them in practice.

### Shipped

- [Measure self-honing audit context size with a bounded fixture](https://github.com/mauza/ai-flow/pull/94) (card self-improvement/measure-audit-context-size)
- [Guard self-honing audit context size against regressions](https://github.com/mauza/ai-flow/pull/95) (card self-improvement/guard-audit-context-size-regressions)
- [Stop audit investigation calls at the cumulative input-token ceiling](https://github.com/mauza/ai-flow/pull/96) (card self-improvement/enforce-audit-investigation-dispatch-limit)
- [Verify observed stream usage is charged before audit retries](https://github.com/mauza/ai-flow/pull/97) (card self-improvement/verify-audit-retry-usage-accounting)
- [Verify audit input-budget accounting across retries](https://github.com/mauza/ai-flow/pull/98) (card self-improvement/verify-audit-budget-retry-boundary)
- [Make audit-budget fixture review reproducible with available tooling](https://github.com/mauza/ai-flow/pull/99) (card self-improvement/run-audit-budget-fixture-in-review-capable-runner)
- [Reserve remaining audit input budget before dispatch](https://github.com/mauza/ai-flow/pull/100) (card self-improvement/enforce-audit-dispatch-input-reservation)
- [Verify audit input reservation at the dispatch boundary](https://github.com/mauza/ai-flow/pull/101) (card self-improvement/verify-audit-dispatch-input-reservation)
- [Report audit investigation budget overruns honestly](https://github.com/mauza/ai-flow/pull/102) (card self-improvement/report-audit-investigation-budget-overruns)

### Failed runs, by cause

- audit_audit: budget_exceeded: input-token limit # reached (1 run(s): r-aa5aab59db)
- collect_failure: rate_limited: litellm.InternalServerError: InternalServerError: OpenAIException - Connection error. (1 run(s): r-cfe18ba9c0)
- continuous_audit_audit: budget_exceeded: request exceeds remaining input-token budget (limit #) (2 run(s): r-515c131e06, r-b3a47a98da)
- enforce_limit## → stuck: The offline regression reproduced the overrun: the audit dispatched four calls totaling # input tokens against a … (truncated) (1 run(s): r-6a0b7fbe0c)
- repair_fixture## → stuck: The focused audit-budget tests passed in the Go-enabled repair runner. The only reported blocker was missing Go … (truncated) (1 run(s): r-6d89170c96)
- verify_offline: flow token budget of # is used up (# used, cached tokens excluded) (1 run(s): r-9b71e2ea8c)

### Stalled schedules (state when written)

- hone-storymaps: No changes made. The newly created budget-overrun reporting task is already in flight, and the remaining actionable budget task is in retry cooldown; scheduling… (truncated)
- storymap-self-improvement: no ready todo user tasks in storymap

### Improvement ledger

- [applied] Bound discovery to the affected contracts and test seams: Runs r-78a6f1baac, r-6d89170c96, and r-83bafb7ff2 spent disproportionate input context on narrowly scoped test or fixture work; r-f02828ea11 continued read-only discovery despite an explicit contract-mapping stopping point. The current instruction to look around has no scope or stopping condition. B… (truncated) (proposal imp-bf51a3e451 on preset:implement, hash cee36ca4bb -> 90d8ba33f0)
- [insufficient evidence] Bound discovery to the affected contracts and test seams: frozen baseline has too few graded runs (proposal imp-bf51a3e451: graded runs 0 -> 0 (need 2 per cohort); success rate unknown -> unknown; targeted failure rate (unbounded-scoped-investigation) unknown -> unknown; mean tokens per graded run unknown -> unknown (usage known for 0 -> 0))
- [applied] Cap repository investigation budgets and hand off partial findings: Runs r-9e634de8c4, r-8a673f4928, and r-8ad0086030 spent 17–32 model calls and 616,791–1,572,809 input tokens on bounded repository investigation. The existing scope and stopping guidance did not prevent this recurring overhead; explicit call and cumulative-input budgets with a partial-findings h… (truncated) (proposal imp-ef35370ce1 on planner:guidance, hash 64d32c8f16 -> 0a57b9feb7)
- [kept] Cap repository investigation budgets and hand off partial findings: no metric regressed (proposal imp-ef35370ce1: graded runs 2 -> 2 (need 2 per cohort); success rate 0.00% -> 50.00%; targeted failure rate (unbounded-repository-investigation) 0.00% -> 0.00%; mean tokens per graded run 4837758.00 -> 740121.00 (usage known for 2 -> 2))
- [shipped] Report audit investigation budget overruns honestly https://github.com/mauza/ai-flow/pull/102
- [shipped] Measure audit dispatch estimate error at the input-budget boundary
- [shipped] Verify audit input reservation at the dispatch boundary https://github.com/mauza/ai-flow/pull/101
- [shipped] Reserve remaining audit input budget before dispatch https://github.com/mauza/ai-flow/pull/100
- [shipped] Verify the audit verifier input-token dispatch limit
- [shipped] Make audit-budget fixture review reproducible with available tooling https://github.com/mauza/ai-flow/pull/99
- [shipped] Verify audit input-budget accounting across retries https://github.com/mauza/ai-flow/pull/98
- [shipped] Verify observed stream usage is charged before audit retries https://github.com/mauza/ai-flow/pull/97
- [shipped] Stop audit investigation calls at the cumulative input-token ceiling https://github.com/mauza/ai-flow/pull/96
- [shipped] Guard self-honing audit context size against regressions https://github.com/mauza/ai-flow/pull/95
- [shipped] Reduce demonstrated self-honing audit context overhead
- [shipped] Measure self-honing audit context size with a bounded fixture https://github.com/mauza/ai-flow/pull/94

## 2026-12-07 to 2026-12-13

This period shipped five story-map improvements that bound LLM calls and self-honing audit context, investigation, and verification, advancing the goal of safe, measurable self-improvement while reducing waste. The ledger reports that the audit investigation bound cut mean tokens per graded run from 254,432.50 to 65,720.50 with no measured regression, though that comparison covers only two runs per cohort. Several runs still stalled or failed because of missing operator evidence, timeouts, model errors, runner disk exhaustion, and inconclusive investigation. The biggest problem to fix next is making blocked work resolve or surface reliably, especially when a run depends on operator receipts or infrastructure.

### Shipped

- [Bound model calls on LLM steps](https://github.com/mauza/ai-flow/pull/89) (card self-improvement/bound-llm-step-model-calls)
- [Measure self-honing context assembly with a bounded fixture](https://github.com/mauza/ai-flow/pull/90) (card self-improvement/bound-self-honing-context-fixture)
- [Bound context supplied to self-honing audit candidates](https://github.com/mauza/ai-flow/pull/91) (card self-improvement/bound-self-honing-audit-context)
- [Cap model calls for self-honing audit investigations](https://github.com/mauza/ai-flow/pull/92) (card self-improvement/bound-self-honing-audit-calls)
- [Verify the self-honing audit call bound with a bounded fixture](https://github.com/mauza/ai-flow/pull/93) (card self-improvement/verify-self-honing-audit-call-bound)

### Failed runs, by cause

- apply_canonical## → timeout: Nobody decided before the timeout (reported via report_blocked) (1 run(s): r-46211e5546)
- check_receipt## → blocked: No operator receipt was attached to the task, so none of the four required live wiring, snapshot-pinning, and c… (truncated) (1 run(s): r-a3d21a398e)
- investigate## → inconclusive: Traced audit context assembly in ContextMarkdown, agentSystemPrompt, harness.go, and honeMapsContext; withou… (truncated) (1 run(s): r-12512641ed)
- locate_seam: agent finished without calling flow_finish (last model reply ended with error: # litellm.MidStreamFallbackError: litellm.Intern… (truncated) (1 run(s): r-7fdaa83470)
- repair## → blocked: The latest Go race check was blocked by runner disk exhaustion during compilation, not by a browse assertion. Stopped … (truncated) (1 run(s): r-2ca7017aa4)
- repair## → stuck: The only blocking review finding is not reproducible against the actual PR base: `origin/main` at `#` is the merge base,… (truncated) (1 run(s): r-daa55ab27b)
- reproduce## → inconclusive: On a disposable checkout of fresh main, eight focused Go tests passed, including the existing Antigravity reje… (truncated) (1 run(s): r-f0dbc89129)

### Improvement ledger

- [applied] Bound audit investigation to two evidence-backed candidates: Runs r-9a3d97afa8 and r-4f0df06b1a consumed 340,093 and 103,595 input tokens while finding no warranted improvement; r-ff61120935 and r-04c462b0bf consumed 282,880 and 84,579 input tokens for one improvement each. The recurring issue is disproportionate investigation spend in a bounded daily audit, … (truncated) (proposal imp-2067ac8e3a on preset:codebase-audit, hash ae1a246cd0 -> f6754932a9)
- [kept] Bound audit investigation to two evidence-backed candidates: no metric regressed (proposal imp-2067ac8e3a: graded runs 2 -> 2 (need 2 per cohort); success rate 100.00% -> 100.00%; targeted failure rate (unbounded-audit-investigation) 0.00% -> 0.00%; mean tokens per graded run 254432.50 -> 65720.50 (usage known for 2 -> 2))
- [shipped] Verify the self-honing audit call bound with a bounded fixture https://github.com/mauza/ai-flow/pull/93
- [shipped] Cap model calls for self-honing audit investigations https://github.com/mauza/ai-flow/pull/92
- [shipped] Bound context supplied to self-honing audit candidates https://github.com/mauza/ai-flow/pull/91
- [shipped] Measure self-honing context assembly with a bounded fixture https://github.com/mauza/ai-flow/pull/90
- [shipped] Bound model calls on LLM steps https://github.com/mauza/ai-flow/pull/89

## 2026-11-30 to 2026-12-06

This period strengthened the self-improvement loop with shipped-work metrics, clearer run-failure evidence, safer quota and scheduling behavior, bounded model work, and health signals for verifying releases. These changes advance the goal of shipping verified improvements while reducing stalls, waste, and harmful automation. The record also shows work applied to bound investigations, while several runs still failed on invalid model selections or infrastructure limits. The biggest problem to fix next is making runs reliably finish and ship, starting with the recurring model-selection failures.

### Shipped

- [Export run outcome and shipped-work metrics](https://github.com/mauza/ai-flow/pull/71) (card self-improvement/run-outcome-metrics)
- [Reject planned flows that use an unavailable provider](https://github.com/mauza/ai-flow/pull/72) (card self-improvement/planner-honors-unavailable-models)
- [Fall back to another model when a direct-upstream harness hits a limit](https://github.com/mauza/ai-flow/pull/73) (card self-improvement/direct-harness-fallback)
- [Collect fleet evidence without holding the schedule lock](https://github.com/mauza/ai-flow/pull/74) (card self-improvement/fleet-evidence-off-schedule-lock)
- [Record a typed cause for the failure that actually ended a run](https://github.com/mauza/ai-flow/pull/75) (card self-improvement/typed-terminal-limit-cause)
- [Require corroboration before a long shared quota hold](https://github.com/mauza/ai-flow/pull/76) (card self-improvement/quota-hold-corroboration)
- [Read the north star on a cold cache without blocking other projects](https://github.com/mauza/ai-flow/pull/77) (card self-improvement/northstar-cold-read-off-lock)
- [Verify cancellation during fleet evidence selection](https://github.com/mauza/ai-flow/pull/78) (card self-improvement/fleet-evidence-cancel-test)
- [Never leave a CI-skipping commit at the head of a pull request](https://github.com/mauza/ai-flow/pull/79) (card self-improvement/ship-pr-head-ci)
- [Enforce a project's no-draft pull request policy in the engine](https://github.com/mauza/ai-flow/pull/80) (card self-improvement/enforce-no-draft-policy)
- [Reject unavailable models configured on action steps](https://github.com/mauza/ai-flow/pull/81) (card self-improvement/validate-action-model-selection)
- [Keep long list outputs intact in loop history](https://github.com/mauza/ai-flow/pull/82) (card self-improvement/loop-history-list-budget)
- [Bound repeated pull request status polling](https://github.com/mauza/ai-flow/pull/83) (card self-improvement/bound-pr-status-polling)
- [Make automatic improvement apply safe under concurrent edits and policy changes](https://github.com/mauza/ai-flow/pull/84) (card self-improvement/auto-apply-concurrency-safe)
- [Evaluate auto-applied improvements and undo the ones that hurt](https://github.com/mauza/ai-flow/pull/85) (card self-improvement/evaluate-applied-improvements)
- [Enforce bounded model work for implementation and verification steps](https://github.com/mauza/ai-flow/pull/86) (card self-improvement/enforce-step-work-budgets)
- [Health signals that prove a control-plane release works](https://github.com/mauza/ai-flow/pull/87) (card self-improvement/self-soak-signals)
- [Ship the repository catalog with the binary, safely](https://github.com/mauza/ai-flow/pull/88) (card self-improvement/ship-catalog-with-binary)

### Failed runs, by cause

- describe_change: rate_limited: antigravity: antigravity ERROR: invalid model selection (--model "gemini-#.#-flash-low" --effort ""): model g… (truncated) (1 run(s): r-0dea5ec328)
- failure_report: rate_limited: antigravity: antigravity ERROR: invalid model selection (--model "gemini-#.#-flash-low" --effort ""): model ge… (truncated) (1 run(s): r-f0abd99dbc)
- implement: node pod failed: DeadlineExceeded: Job was active longer than specified deadline (exit #, OOMKilled ) (1 run(s): r-c94d8ce241)
- locate_seams: agent finished without calling flow_finish: agy: exit status #: …ni # Neon (High) (1 run(s): r-aae7728076)
- locate_seams: node timed out before calling flow_finish (1 run(s): r-0702879f98)
- summarize_pr: rate_limited: antigravity: antigravity ERROR: invalid model selection (--model "gemini-#.#-flash-low" --effort ""): model gemi… (truncated) (1 run(s): r-3b8c5bab35)
- wire_soak## → stuck: Committed local verification as #: Prometheus confirms both scoped rules, and the real monitor-deploy evaluator disti… (truncated) (1 run(s): r-7e1bb7e13e)

### Improvement ledger

- [shipped] Ship the repository catalog with the binary, safely https://github.com/mauza/ai-flow/pull/88
- [shipped] Health signals that prove a control-plane release works https://github.com/mauza/ai-flow/pull/87
- [shipped] Enforce bounded model work for implementation and verification steps https://github.com/mauza/ai-flow/pull/86
- [shipped] Evaluate auto-applied improvements and undo the ones that hurt https://github.com/mauza/ai-flow/pull/85
- [shipped] Recover bounded transient repository clone failures before failing a step
- [shipped] Make automatic improvement apply safe under concurrent edits and policy changes https://github.com/mauza/ai-flow/pull/84
- [applied] Bound investigation scope and stop when evidence supports a cause
- [shipped] Bound repeated pull request status polling https://github.com/mauza/ai-flow/pull/83
- [shipped] Keep long list outputs intact in loop history https://github.com/mauza/ai-flow/pull/82
- [shipped] Reject unavailable models configured on action steps https://github.com/mauza/ai-flow/pull/81
- [shipped] Enforce a project's no-draft pull request policy in the engine https://github.com/mauza/ai-flow/pull/80
- [shipped] Never leave a CI-skipping commit at the head of a pull request https://github.com/mauza/ai-flow/pull/79
- [shipped] Verify cancellation during fleet evidence selection https://github.com/mauza/ai-flow/pull/78
- [shipped] Read the north star on a cold cache without blocking other projects https://github.com/mauza/ai-flow/pull/77
- [applied] Bound repository tracing to unresolved mapping questions
- [shipped] Require corroboration before a long shared quota hold https://github.com/mauza/ai-flow/pull/76
- [shipped] Record a typed cause for the failure that actually ended a run https://github.com/mauza/ai-flow/pull/75
- [shipped] Collect fleet evidence without holding the schedule lock https://github.com/mauza/ai-flow/pull/74
- [shipped] Fall back to another model when a direct-upstream harness hits a limit https://github.com/mauza/ai-flow/pull/73
- [shipped] Reject planned flows that use an unavailable provider https://github.com/mauza/ai-flow/pull/72
- [shipped] Export run outcome and shipped-work metrics https://github.com/mauza/ai-flow/pull/71

## 2026-11-23 to 2026-11-29

The recorded work found no story-map changes to make, but the supplied live metrics show no verified completed tasks, leaving progress toward safely shipped, measurable improvements unproven. One self-improvement run is queued, with none active. The biggest problem to fix next is the stalled schedule: establish why it is not producing verified completions, then unblock it.

### Stalled schedules (state when written)

- hone-storymaps: No map changes were needed: R1 still has 13 ready tasks and R2 has 3, while the supplied live metrics show no verified completed tasks. The recent review findin… (truncated)
- storymap-self-improvement: 0 run(s) active and 1 queued in project ai-flow (max 1)
