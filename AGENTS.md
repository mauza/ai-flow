# ai-flow: agent notes

Per-task agent flows on Kubernetes: one Go binary (API + embedded React UI, state-machine engine, broker, planner,
`ai-flow node` pod runner); each step runs as a Job in `ai-flow-runs`. Public repo (GPL-3.0): code and docs stay
generic; this file is the one place for the home install. Never put credentials here.
Design: `docs/SPEC.md`; reliability: `docs/RELIABILITY.md`; releasing itself: `docs/LOOPS.md`; product: `docs/PRODUCT.md`.

Prod: **http://ai-flow:8080** (tailnet-only, no app auth), namespace and Argo app `ai-flow`, config in home-k8s
`apps/ai-flow/` (read its README; don't copy it here).

## Build and test

- `make test`, `make test-race`, `make lint`, `make test-templates`.
- UI: `cd web && npm ci && npm run build`; browser tests need the system Chromium:
  `PLAYWRIGHT_CHROMIUM_EXECUTABLE=/usr/bin/chromium npm test`.
- `make dev-local` runs everything on the host. kind (`make dev-up`) doesn't work here: ufw blocks its pods from host ports.

## Ship it

Verified changes ship without asking: merge to `main` and push. CI's `release` job publishes the images and Image Updater
deploys them. Ask first only for data loss or a deploy that would fail active runs.

- Before deploying: `curl -s http://ai-flow:8080/api/runs | jq -r '.[].status' | sort | uniq -c`. A restart interrupts
  in-flight planning, and a change to the snapshot fingerprint format fails active runs, so ship that only with no
  queued, running or waiting runs. Agent steps survive a restart.
- Bad build: run the `rollback.yml` workflow with the full sha.
- Verify: `argo-wait ai-flow`, `/healthz`, and `/api/version` shows the commit. Config merges log
  `took catalog or project changes ...`; conflicts show as `files_error`.

Manual fallback, for emergencies:

1. `cd ~/Projects/ai-flow-release && git pull --ff-only && make release REGISTRY=docker.mau.guru/library`. Release ONLY
   from that worktree; `~/Projects/ai-flow` is for feature branches.
2. In home-k8s, pin everything in ONE commit, full sha first (the short replace would mangle it). Read the current pins,
   never reuse the sha you last deployed:
   ```sh
   bump-pin <old-full-sha> <new-full-sha> argo/apps/ai-flow.yaml
   ship-pin -a ai-flow -m "ai-flow <short>: <why>" <old-short> <short> \
     argo/apps/ai-flow.yaml apps/ai-flow/values.yaml apps/ai-flow/config.yaml
   ```

## Traps

- SQLite is on `nfs-client` on purpose. After a node dies the new pod waits about 90 s for the NFS lease.
- Catalog and projects live in the DB (UI-editable); a changed home-k8s config.yaml entry replaces its DB entry.
  Reseed = delete the `config/` kv keys.
- Flow YAML is parsed by `sigs.k8s.io/yaml`: outcomes `yes`/`no` become booleans; quote them.
- Prod GITHUB_TOKEN can't read Checks, so CI status comes from Actions jobs.
- Stacked PRs: merging the base with `--delete-branch` closes the stacked PR; retarget first.
- Inside an ai-flow step (any project) the flow owns commits, PRs, merges and deploys, and the clone can't
  `git fetch/pull/push`.
