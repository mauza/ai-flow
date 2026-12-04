#!/usr/bin/env bash
# Run inside agent-web, or put the candidate browse launcher on PATH.
set -euo pipefail

fixture=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/browse-fixture.html
scratch=$(mktemp -d)
trap 'if [[ -n ${server_pid:-} ]]; then kill "$server_pid" 2>/dev/null || true; wait "$server_pid" 2>/dev/null || true; fi; rm -rf -- "$scratch"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

python3 - "$fixture" "$scratch/port" 2>"$scratch/server.log" <<'PY' &
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

fixture, port_file = map(Path, sys.argv[1:])
body = fixture.read_bytes()

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != '/':
            self.send_response(204)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header('Content-Type', 'text/html; charset=utf-8')
        self.send_header('Cache-Control', 'no-store')
        self.end_headers()
        self.wfile.write(body)

with HTTPServer(('127.0.0.1', 0), Handler) as server:
    port_file.write_text(str(server.server_port))
    server.serve_forever()
PY
server_pid=$!
for ((i = 0; i < 50; i++)); do
    [[ -s "$scratch/port" ]] && break
    sleep 0.1
done
if [[ ! -s "$scratch/port" ]]; then
    echo 'Setup failed: fixture server did not start' >&2
    cat "$scratch/server.log" >&2
    exit 2
fi
url="http://127.0.0.1:$(<"$scratch/port")/"

# Model the runner's step-scoped HOME and flow files. Keep the URL and TMPDIR
# shared so moving to a new step cannot hide an origin- or temp-global session.
mkdir -p "$scratch"/{first,second}/flow/home "$scratch/tmp"
for step in first second; do
    printf '{"node":"%s"}\n' "$step" > "$scratch/$step/flow/bundle.json"
done

probe() {
    local flow="$scratch/$1/flow" action="$2" report
    shift 2
    if ! report=$(HOME="$flow/home" TMPDIR="$scratch/tmp" \
        AI_FLOW_BUNDLE="$flow/bundle.json" AI_FLOW_RESULT="$flow/result.json" \
        timeout 35s browse "$url" --viewport 390x844 --wait 100 "$@" --eval 'probe()'); then
        printf 'Could not complete browse action (%s): %s\n' "$action" "$report" >&2
        exit 2
    fi
    if ! state=$(jq -ce '.evals[0] | objects' <<< "$report"); then
        printf 'Missing fixture probe (%s): %s\n' "$action" "$report" >&2
        exit 2
    fi
}

failures=0
check() {
    local label=$1
    shift
    if ! jq -e "$@" <<< "$state" >/dev/null; then
        printf 'Behavioral assertion failed: %s\n  observed %s\n' "$label" "$state" >&2
        failures=$((failures + 1))
    fi
}

probe first 'focus and type' --click '#entry' --type crane
check 'phone viewport is 390x844 with touch enabled' '.width == 390 and .height == 844 and .touchPoints > 0'
check 'typing crane fills the focused input on the initial page' \
    '.focused and .value == "crane" and .loads == 1 and .submitted == null and .taps == 0 and .pageId == .sessionId'
(( failures == 0 )) || exit 1
page=$(jq -r .pageId <<< "$state")
session=$(jq -r .sessionId <<< "$state")

probe first 'press Enter' --key Enter
check 'Enter in the next call submits crane from the same focused page' \
    --arg page "$page" '.pageId == $page and .focused and .value == "crane" and .submitted == "crane"'

probe first 'tap' --tap 50,120
check 'tap delivers a touch event on the same page without losing the submission' \
    --arg page "$page" '.pageId == $page and .taps == 1 and .submitted == "crane"'

probe first 'reload' --click '#reload'
check 'reload replaces the document but preserves the session and its state' \
    --arg page "$page" --arg session "$session" \
    '.pageId != $page and .navigation == "reload" and .loads == 2 and .sessionId == $session and .submitted == "crane" and .taps == 1'

probe second 'open fixture in a separate step'
check 'separate step opens a fresh page and cannot see the first step state' \
    --arg page "$page" --arg session "$session" \
    '.pageId != $page and .loads == 1 and .sessionId != $session and .value == "" and .submitted == null and .taps == 0'

(( failures == 0 )) || exit 1
echo 'Browser runtime self-test passed'
