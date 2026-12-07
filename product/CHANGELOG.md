# Changelog

<!-- Written by ai-flow from its own records, newest entry first. Do not edit by hand: the whole file is regenerated. -->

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
