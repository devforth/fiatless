#!/usr/bin/env bash
#
# console-e2e.sh [go test flags...] — runs every Go test that drives the console's own code under Node, one test a go
# test, with FIATLESS_CONSOLE_NODE_BIN set (without it each one skips). A test is found by its call to consoleNodeBin(t)
# or its read of FIATLESS_CONSOLE_NODE_BIN inside its own top-level func Test...(t *testing.T). Each runs under go test
# -json and passes only on a pass event that names it: one that skips, fails or never runs fails the script.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../../application/backend"

[[ -n ${FIATLESS_CONSOLE_NODE_BIN:-} ]] || { echo "FIATLESS_CONSOLE_NODE_BIN is not set: every console test would skip" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is not on PATH: it reads the output of go test -json" >&2; exit 1; }

# "<package dir> <test>" for each test that drives the console.
found=$(grep -rlE --include='*_test.go' 'consoleNodeBin\(t\)|"FIATLESS_CONSOLE_NODE_BIN"' . | sort | xargs -r awk '
    FNR == 1 { test = "" }
    /^func / { test = ""; if ($0 ~ /^func Test[A-Za-z0-9_]*\(t \*testing\.T\) \{$/) { test = $2; sub(/\(.*/, "", test) } }
    test != "" && /consoleNodeBin\(t\)|Getenv\("FIATLESS_CONSOLE_NODE_BIN"\)/ {
        dir = FILENAME; sub(/\/[^\/]*$/, "", dir); print dir " " test
    }
' | sort -u)
if [[ -z $found ]]; then
    echo "no test drives the console: nothing to run" >&2
    exit 1
fi

events=$(mktemp)
trap 'rm -f "$events"' EXIT
status=0
while read -r dir test; do
    echo "== $dir $test"
    go test -json -count=1 "$@" -run "^$test\$" "$dir" </dev/null >"$events" || status=1
    jq -j 'select(.Output) | .Output' "$events" | grep -E '^ *([A-Za-z0-9_]+_test\.go:[0-9]+:|--- (PASS|FAIL|SKIP))' || true
    if ! jq -e --arg test "$test" 'select(.Action == "pass" and .Test == $test)' "$events" >/dev/null; then
        jq -j 'select(.Output) | .Output' "$events" | tail -n 200
        echo "$dir $test did not pass: no pass event names it (it failed, skipped or never ran)" >&2
        status=1
    fi
done <<<"$found"
exit "$status"
