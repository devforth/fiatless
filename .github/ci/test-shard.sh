#!/usr/bin/env bash
#
# test-shard.sh INDEX COUNT — the backend packages of shard INDEX (from 0, CI's INDEX+1) of COUNT, one per line, from
# application/backend. Every package `go list ./...` prints lands in exactly one shard: longest first, each to the
# shard with the least time so far, by the seconds test-weights.txt records; a package not recorded there counts 30 s.
#
#   test-shard.sh --check COUNT     # fails unless the COUNT shards hold every package exactly once; names them 1..COUNT
#
# Refresh the weights from a full run of the ordinary suite (budget tests skip themselves):
#   go test -json -count=1 ./... | jq -r 'select(.Test == null and (.Action == "pass" or .Action == "fail"))
#     | "\(.Elapsed | ceil) \(.Package)"' | sort -rn > ../../.github/ci/test-weights.txt
set -euo pipefail

weights=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/test-weights.txt

# shard WANT COUNT: the packages of shard WANT.
shard() {
    go list ./... | awk -v want="$1" -v count="$2" -v weights="$weights" '
        BEGIN { while ((getline line < weights) > 0) if (split(line, f, " ") == 2) w[f[2]] = f[1] }
        { pkg[NR] = $0; cost[NR] = ($0 in w) ? w[$0] + 0 : 30; order[NR] = NR }
        END {
            # Longest first, then by name, so every shard of one tree is computed alike.
            for (i = 2; i <= NR; i++)
                for (j = i; j > 1; j--) {
                    a = order[j]; b = order[j - 1]
                    if (cost[a] < cost[b] || (cost[a] == cost[b] && pkg[a] > pkg[b])) break
                    order[j] = b; order[j - 1] = a
                }
            for (i = 1; i <= NR; i++) {
                best = 0
                for (s = 1; s < count; s++) if (load[s] + 0 < load[best] + 0) best = s
                load[best] += cost[order[i]]
                if (best == want) print pkg[order[i]]
            }
        }'
}

if [[ ${1:-} == --check ]]; then
    count=${2:?usage: test-shard.sh --check COUNT}
    all=$(go list ./... | sort)
    held=$(for ((i = 0; i < count; i++)); do shard "$i" "$count"; done | sort)
    if [[ $held != "$all" ]]; then
        echo "the $count shards do not hold every package exactly once:" >&2
        diff <(printf '%s\n' "$all") <(printf '%s\n' "$held") >&2 || true
        exit 1
    fi
    for ((i = 0; i < count; i++)); do
        echo "shard $((i + 1)) of $count: $(shard "$i" "$count" | wc -l) packages"
    done
    exit 0
fi

index=${1:?usage: test-shard.sh INDEX COUNT}
count=${2:?usage: test-shard.sh INDEX COUNT}
if ! [[ $index =~ ^[0-9]+$ && $count =~ ^[1-9][0-9]*$ && $index -lt $count ]]; then
    echo "usage: test-shard.sh INDEX COUNT, with 0 <= INDEX < COUNT" >&2
    exit 2
fi
packages=$(shard "$index" "$count")
if [[ -z $packages ]]; then
    echo "shard $((index + 1)) of $count holds no package" >&2
    exit 1
fi
printf '%s\n' "$packages"
