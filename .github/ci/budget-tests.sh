#!/usr/bin/env bash
#
# budget-tests.sh [go test flags...] — runs every test that calls testutil.Budget, alone: one test a go test, so
# -timeout bounds each, with FIATLESS_BUDGET_TESTS=1. Their verdicts are wall-clock budgets or attacker-scale data,
# so run them on a quiet host: CI's budget job does, and so does a merge before it calls a suite green.
#
#   .github/ci/budget-tests.sh              # every budget test
#   .github/ci/budget-tests.sh -list        # name them, run nothing
#
# A test is found by its line `testutil.Budget(t)` inside its own top-level `func Test...(t *testing.T)`. A call
# anywhere else would skip a test this script never runs, so it fails the script. Each runs under go test -json and
# passes only on a pass event that names it: one a build constraint compiles out, or that skips, fails the script.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../../application/backend"

list=
if [[ ${1:-} == -list ]]; then
    list=1
    shift
fi

# "<package dir> <test>" for each budget test; "! <file>:<line>" for a call outside a test's own body.
found=$(grep -rl --include='*_test.go' 'testutil\.Budget(' . | sort | xargs -r awk '
    FNR == 1 { test = "" }
    /^func / { test = ""; if ($0 ~ /^func Test[A-Za-z0-9_]*\(t \*testing\.T\) \{$/) { test = $2; sub(/\(.*/, "", test) } }
    /testutil\.Budget\(/ {
        if (test != "" && $0 ~ /^\ttestutil\.Budget\(t\)$/) { dir = FILENAME; sub(/\/[^\/]*$/, "", dir); print dir " " test }
        else print "! " FILENAME ":" FNR
    }
' | sort -u)

if grep -q '^! ' <<<"$found"; then
    echo "testutil.Budget is called outside a test's own body, so the test it skips is never run here:" >&2
    grep '^! ' <<<"$found" | sed 's/^! /  /' >&2
    echo "call it as the first statement of a top-level func Test...(t *testing.T)" >&2
    exit 1
fi
if [[ -z $found ]]; then
    echo "no test calls testutil.Budget: nothing to run" >&2
    exit 1
fi
if [[ -n $list ]]; then
    printf '%s\n' "$found"
    exit 0
fi
command -v jq >/dev/null || { echo "jq is not on PATH: it prints the output of go test -json" >&2; exit 1; }

events=$(mktemp)
trap 'rm -f "$events"' EXIT
status=0
while read -r dir test; do
    echo "== $dir $test"
    # The full output stays in a file: streamed, the SQL log of a scale test is millions of lines and the runner's
    # upload of it held the tests back past the job's timeout. The log gets the test's own lines and its verdict.
    FIATLESS_BUDGET_TESTS=1 go test -json -count=1 -p=1 "$@" -run "^$test\$" "$dir" </dev/null >"$events" || status=1
    jq -j 'select(.Output) | .Output' "$events" | grep -E '^ *([A-Za-z0-9_]+_test\.go:[0-9]+:|--- (PASS|FAIL|SKIP))' || true
    if ! jq -e --arg test "$test" 'select(.Action == "pass" and .Test == $test)' "$events" >/dev/null; then
        jq -j 'select(.Output) | .Output' "$events" | tail -n 300
        echo "$dir $test did not pass: no pass event names it (it failed, skipped or never ran, or a build constraint left it out)" >&2
        status=1
    fi
done <<<"$found"
exit "$status"
