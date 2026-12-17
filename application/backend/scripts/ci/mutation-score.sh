#!/usr/bin/env bash
# Mutation score for the packages whose tests need no database.
#
# WHY THE FLAGS ARE PINNED. gremlins derives every mutant's deadline from one
# coverage-gathering run, and Go serves that run from its build cache in
# milliseconds -- so the default invocation gives each mutant a deadline it
# cannot meet, reports TIMED OUT, and then EXCLUDES timeouts from both terms of
# `efficacy = killed / (killed + lived)`. On internal/ledger that reads
# "Test efficacy: 100.00%" having executed 6 of 68 mutants. The run with the
# FEWEST kills reports the BEST score. Hence:
#
#   GOFLAGS=-count=1        the coverage run is not served from the cache
#   --workers 1             four workers on a loaded host is not reproducible:
#                           five identical runs gave Killed 45/14/6/6/10
#   --timeout-coefficient   pinned, never lowered to buy speed
#
# WHAT IS GATED. The LIVED count per package, from mutation-baseline.tsv, and
# only downwards. Never an efficacy percentage: efficacy RISES when tests are
# deleted, because their mutants move from LIVED to NOT COVERED.
#
# WHERE IT RUNS. A copy of the module. gremlins rewrites source to mutate it;
# this repository has committed two deliberate mutants in one minute before.
set -euo pipefail

coefficient=20
baseline="$(cd "$(dirname "$0")" && pwd)/mutation-baseline.tsv"
module="$(cd "$(dirname "$0")/../.." && pwd)"
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

# At its place in the repository: internal/wallet's test reads the release contract there.
mkdir -p "$workdir/application" "$workdir/scripts/release"
cp -r "$module" "$workdir/application/backend"
cp "$module/../../scripts/release/verify-production-contract.sh" "$workdir/scripts/release/"
cd "$workdir/application/backend"

packages=()
while IFS=$'\t' read -r pkg _ _ _; do
    [[ "$pkg" =~ ^# ]] && continue
    [[ -z "$pkg" ]] && continue
    packages+=("$pkg")
done < "$baseline"

status=0
printf '%-46s %6s %6s %7s %8s %s\n' package killed lived timeout notcover verdict
for pkg in "${packages[@]}"; do
    want_lived=$(awk -F'\t' -v p="$pkg" '$1==p{print $2}' "$baseline")
    want_timeouts=$(awk -F'\t' -v p="$pkg" '$1==p{print $3}' "$baseline")
    report="$workdir/$(echo "$pkg" | tr / _).json"

    ( cd "$pkg" && GOFLAGS=-count=1 gremlins unleash \
        --workers 1 --timeout-coefficient "$coefficient" \
        --output "$report" ) >/dev/null 2>&1 || true

    if [[ ! -s "$report" ]]; then
        printf '%-46s %6s %6s %7s %8s %s\n' "$pkg" - - - - "NO REPORT"
        status=1
        continue
    fi

    read -r killed lived timeout notcover notviable total < <(python3 - "$report" <<'PY'
import json, sys, collections
report = json.load(open(sys.argv[1]))
counts = collections.Counter()
total = 0
for f in report.get("files", []):
    for m in f.get("mutations", []):
        counts[m.get("status", "?")] += 1
        total += 1
print(counts["KILLED"], counts["LIVED"], counts["TIMED OUT"],
      counts["NOT COVERED"], counts["NOT VIABLE"], total)
PY
    )

    verdict=ok
    # the identity: every mutant the report lists carries exactly one verdict.
    if (( killed + lived + timeout + notcover + notviable != total )); then
        verdict="ACCOUNTING $((killed+lived+timeout+notcover+notviable)) != $total"; status=1
    elif (( lived > want_lived )); then
        verdict="LIVED $lived > baseline $want_lived"; status=1
    elif (( timeout != want_timeouts )); then
        verdict="TIMEOUTS $timeout != baseline $want_timeouts"; status=1
    elif (( lived < want_lived )); then
        verdict="improved: lived $lived < $want_lived, lower the baseline"
    fi
    printf '%-46s %6d %6d %7d %8d %s\n' "$pkg" "$killed" "$lived" "$timeout" "$notcover" "$verdict"
done
exit $status
