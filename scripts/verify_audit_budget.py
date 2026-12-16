#!/usr/bin/env python3
"""Run the local audit-budget retry-boundary fixture for review."""

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time


PACKAGE = "github.com/mauza/ai-flow/internal/runner"
TEST = "TestAuditInputBudgetRetryBoundary"
TIME_LIMIT = 180


def run_go(args, repo, env, deadline):
    # Leave part of the shared budget for killing and reaping the process group.
    cutoff = deadline - 1
    if time.monotonic() >= cutoff:
        raise subprocess.TimeoutExpired(args, TIME_LIMIT)
    proc = subprocess.Popen(
        args, cwd=repo, env=env, start_new_session=True,
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        encoding="utf-8", errors="replace",
    )
    try:
        output, _ = proc.communicate(timeout=max(0, cutoff - time.monotonic()))
    except subprocess.TimeoutExpired:
        try:
            os.killpg(proc.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        proc.stdout.close()
        try:
            proc.wait(timeout=max(0, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            pass  # Do not extend the deadline to wait for a killed process.
        raise
    return proc.returncode, output


def fixture_result(output):
    passed = False
    diagnostics = []
    for line in output.splitlines():
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            diagnostics.append(line)
            continue
        if not isinstance(event, dict):
            continue
        if event.get("Package") == PACKAGE and event.get("Test") == TEST:
            if event.get("Action") == "pass":
                passed = True
            elif event.get("Action") in ("skip", "fail"):
                passed = False
        if event.get("Output"):
            diagnostics.append(event["Output"].rstrip())
    return passed, diagnostics


def report(status, code, version="unknown", detail=""):
    print(f"package={PACKAGE} test={TEST} go={version} status={status}")
    if detail:
        print(detail, file=sys.stderr)
    return code


def main():
    deadline = time.monotonic() + TIME_LIMIT
    go = shutil.which("go")
    if go is None:
        return report("missing-go", 77, "missing",
                      "Go is missing from PATH; no fixture ran; the environment is the blocker.")

    repo = Path(__file__).resolve().parents[1]
    # Keep tool and cache paths, not provider credentials or ambient Go flags.
    env = {key: os.environ[key] for key in
           ("PATH", "HOME", "TMPDIR", "XDG_CACHE_HOME", "GOPATH", "GOCACHE", "GOMODCACHE")
           if key in os.environ}
    env.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOAUTH="off",
               GOPROXY="https://proxy.golang.org")
    version = "unknown"
    try:
        go = os.path.abspath(go)
        code, output = run_go([go, "version"], repo, env, deadline)
        fields = output.split()
        if code or fields[:2] != ["go", "version"] or len(fields) < 3:
            return report("fail", 1, detail=f"Could not read Go version: {output.strip()}")
        version = fields[2]
        code, output = run_go(
            [go, "test", "-json", "-mod=readonly", "-count=1", "-run", f"^{TEST}$", PACKAGE],
            repo, env, deadline,
        )
    except subprocess.TimeoutExpired:
        return report("timeout", 124, version, "The three-minute verification deadline expired.")
    except OSError as exc:
        return report("fail", 1, version, str(exc))

    passed, diagnostics = fixture_result(output)
    if code == 0 and passed:
        return report("pass", 0, version)
    reason = f"go test exited {code}." if code else "No explicit fixture pass was reported."
    return report("fail", 1, version, "\n".join([reason, *diagnostics[-12:]]))


if __name__ == "__main__":
    sys.exit(main())
