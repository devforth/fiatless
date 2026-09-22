#!/usr/bin/env bash
# How much of what this schema can refuse with does the suite ever reach?
#
# WHY IT IS TWO PASSES AND NOT A TEST. The log is written by every package's
# test binary, and `go test ./internal/...` runs those as separate processes in
# an unspecified order. A Go test that read the log would be reading whatever
# happened to be flushed when its own package ran. So: pass one runs the suite
# and writes the log, pass two reads it against a freshly built schema.
#
# WHERE THE RECORD COMES FROM. testutil's gorm logger, which sees the error for
# every statement the suite runs. Not the refusal assertion helper: that would
# have measured only the tests already migrated to it, and the figure would
# describe the migration rather than the suite.
#
# WHAT IS GATED. The count of distinct RAISE arms and named constraints the
# suite REACHES, from the floors in refusal_arm_coverage_test.go, and only
# downwards. Reaching an arm is weaker than asserting which arm fired -- that is
# TestEveryRefusalAssertionNamesWhatRefused's job -- but an arm the suite never
# reaches is provably unasserted, and this is the only measurement of that.
set -euo pipefail

cd "$(dirname "$0")/../.."

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT
log="$workdir/refusals.tsv"
report="${FIATLESS_REFUSAL_REPORT:-$workdir/unproven.tsv}"

echo "pass 1/2: the suite, recording every refusal it provokes"
FIATLESS_REFUSAL_LOG="$log" go test -p "${TEST_PARALLEL:-4}" -count=1 ./internal/...

echo "pass 2/2: reconciling against the catalog"
FIATLESS_REFUSAL_RECONCILE="$log" FIATLESS_REFUSAL_REPORT="$report" \
    go test -count=1 -v -run TestRefusalArmCoverage ./internal/schemaupgrade/

if [[ -n "${FIATLESS_REFUSAL_REPORT:-}" ]]; then
    echo "unreached arms and constraints written to $report"
fi
