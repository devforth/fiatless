#!/usr/bin/env bash
#
# omnibus-start.sh <image> — the image run as its quick start runs it, with no network, each case on a fresh volume:
#   0. the console ships without a test or a development tool, so the --omit=dev audit reads all it runs;
#   1. no setting at all turns healthy and /readyz ready, the api takes the console's generated key, and the first
#      console password shows once;
#   2. a stop is ordered, PostgreSQL last, and the start after it keeps every generated secret and shows no password;
#   3. a second container on that volume, and a container with no volume, refuse to start;
#   4. on mainnet, which takes the same defaults and reaches its embedded database over the socket without TLS too, a
#      network left out leaves /readyz degraded and the container healthy: the health check asks /livez; the console
#      holds no seed, and the api not the console's session secret;
#   5. an api that exits 75 to compose a network it left out is started again;
#   6. DATABASE_URL set starts no embedded server;
#   7. application/deploy/fiatless-cli runs a command in the running container, and beside a stopped one's volume.
set -euo pipefail

image=${1:?usage: omnibus-start.sh <image>}
cli=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/application/deploy/fiatless-cli
run=fiatless-omnibus-$$
work=$(mktemp -d)
names=()
cleanup() {
    local name
    for name in "${names[@]}"; do docker rm -fv "$run-$name" >/dev/null 2>&1 || true; done
    for name in "${names[@]}"; do docker volume rm "$run-$name" >/dev/null 2>&1 || true; done
    rm -rf "$work"
}
trap cleanup EXIT

fail() {
    printf 'FAIL %s\n' "$*" >&2
    exit 1
}

# start <name> <volume or ''> [docker run options...]: detached, with no network.
start() {
    local name=$1 volume=$2
    shift 2
    names+=("$name")
    local -a mount=()
    [[ -n $volume ]] && mount=(-v "$run-$volume:/var/lib/fiatless")
    docker run -d --name "$run-$name" --network none "${mount[@]}" "$@" "$image" >/dev/null
}

# state <name>: healthy, unhealthy, starting, or exited:<code>.
state() { docker inspect -f '{{if .State.Running}}{{.State.Health.Status}}{{else}}exited:{{.State.ExitCode}}{{end}}' "$run-$1"; }

# settle <name>: waits up to 5 minutes for healthy or an exit, and prints which.
settle() {
    local status
    for _ in $(seq 150); do
        status=$(state "$1")
        [[ $status == healthy || $status == exited:* ]] && break
        sleep 2
    done
    printf '%s' "$status"
}

logs() { docker logs "$run-$1" 2>&1; }
readyz() { docker exec "$run-$1" wget -S -q -O - http://127.0.0.1:8080/readyz 2>&1 || true; }
secrets() { docker exec "$run-$1" sh -c 'cat /var/lib/fiatless/secrets/* | sha256sum'; }
# The first line matching a pattern at or after a line.
line() { awk -v from="$3" -v pattern="$2" 'NR >= from && $0 ~ pattern { print NR; exit }' <<<"$(logs "$1")"; }

shipped=$(docker run --rm --network none --entrypoint sh "$image" -c 'cd /code && ls -d node_modules/tsx \
    node_modules/esbuild node_modules/@esbuild node_modules/@redocly node_modules/typescript 2>/dev/null
    find . -path ./node_modules -prune -o \( -name "*.test.ts" -o -name "*.e2e.ts" \) -print') || true
[[ -z $shipped ]] || fail "the image ships what only development needs:
$shipped"
echo "ok   the console ships no test and no development tool"

start fresh fresh
status=$(settle fresh)
[[ $status == healthy ]] || fail "a fresh volume is $status, want healthy:
$(logs fresh | tail -n 40)"
[[ $(readyz fresh) == *'"status":"ready"'* ]] || fail "a fresh volume's /readyz is not ready: $(readyz fresh)"
[[ $(logs fresh | grep -c '  password: ') == 1 ]] || fail "the first console password shows $(logs fresh | grep -c '  password: ') times, want once"
answer=$(docker exec "$run-fresh" sh -c 'wget -S -q -O /dev/null http://127.0.0.1:8080/api/v1/admin/treasury \
    --header "Authorization: Bearer $(cat /var/lib/fiatless/secrets/console-api-key)" 2>&1 | grep -m 1 HTTP/') || true
[[ $answer == *' 200 '* ]] || fail "the api refuses the console's generated key: $answer"
echo "ok   fresh volume: healthy, /readyz ready, the console's key taken, the first password shown once"

before=$(secrets fresh)
start second fresh
[[ $(settle second) == exited:1 && $(logs second) == *'another container is running on this volume'* ]] ||
    fail "a second container on a volume in use started: $(logs second | tail -n 5)"
start bare ''
[[ $(settle bare) == exited:1 && $(logs bare) == *'nothing is mounted at /var/lib/fiatless'* ]] ||
    fail "a container with no volume started: $(logs bare | tail -n 5)"
echo "ok   a second container on the volume, and one with no volume, refuse to start"

stopped=$(($(logs fresh | wc -l) + 1))
docker stop -t 60 "$run-fresh" >/dev/null
console=$(line fresh 'fiatless-start: stopping the console' "$stopped")
api=$(line fresh 'fiatless-start: stopping the api' "$stopped")
drained=$(line fresh '"msg":"Shutdown complete"' "$stopped")
database=$(line fresh 'fiatless-start: stopping PostgreSQL' "$stopped")
down=$(line fresh 'database system is shut down' "$stopped")
[[ -n $console && -n $api && -n $drained && -n $database && -n $down &&
    $console -lt $api && $api -lt $drained && $drained -lt $database && $database -lt $down ]] ||
    fail "the stop is not the console, the api, then PostgreSQL:
$(logs fresh | tail -n +"$stopped")"
[[ $(state fresh) == exited:0 ]] || fail "a stop ended the container as $(state fresh), want exited:0"
[[ $(FIATLESS_CONTAINER=$run-fresh FIATLESS_ENV_FILE=/dev/null "$cli" history 2>&1) == *'no active deposit wallets exist yet'* ]] ||
    fail "fiatless-cli did not run a command beside the stopped container's volume"
docker start "$run-fresh" >/dev/null
[[ $(settle fresh) == healthy ]] || fail "a restart is $(state fresh):
$(logs fresh | tail -n 40)"
[[ $(secrets fresh) == "$before" ]] || fail "a restart changed the generated secrets"
[[ $(logs fresh | grep -c '  password: ') == 1 ]] || fail "a restart showed the first password again"
echo "ok   a stop is ordered, PostgreSQL last; a restart keeps the generated secrets and shows no password"
[[ $(FIATLESS_CONTAINER=$run-fresh "$cli" history 2>&1) == *'no active deposit wallets exist yet'* ]] ||
    fail "fiatless-cli did not run a command in the running container"
echo "ok   fiatless-cli runs a command in the running container and beside a stopped one's volume"

start leftout leftout -e MODE=mainnet -e TRON_WALLET_MNEMONIC=fiatless-ci-not-a-seed \
    -e "ADMINFORTH_SECRET=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
[[ $(settle leftout) == healthy ]] || fail "a network left out on mainnet made the container $(state leftout), want healthy:
$(logs leftout | tail -n 40)"
[[ $(readyz leftout) == *' 503 '* ]] || fail "a network left out, yet /readyz answers: $(readyz leftout)"
echo "ok   mainnet with a network left out: /readyz degraded, the container healthy"
# The names each process was started with, never a value.
names() { docker exec "$run-leftout" sh -c "tr '\0' '\n' </proc/\$(pgrep -o -f '$1')/environ | cut -d= -f1"; }
[[ $(names 'node index.js') != *MNEMONIC* ]] || fail "the console process holds a seed setting"
[[ $(names '^/app/fiatless') != *ADMINFORTH_SECRET* ]] || fail "the api process holds the console's session secret"
echo "ok   the console holds no seed, and the api not the console's session secret"

# The api's first start exits 75; the one after runs the real start.
docker run --rm --entrypoint cat "$image" /usr/local/bin/fiatless >"$work/fiatless"
cat >"$work/first-exits-75" <<'EOF'
#!/bin/bash
[[ -e /run/fiatless/ci-exited ]] && exec bash /ci/fiatless "$@"
: >/run/fiatless/ci-exited
exit 75
EOF
chmod 0755 "$work" "$work/first-exits-75"
chmod 0644 "$work/fiatless"
start recompose recompose -v "$work:/ci:ro" -v "$work/first-exits-75:/usr/local/bin/fiatless:ro"
[[ $(settle recompose) == healthy ]] || fail "an api that exited 75 left the container $(state recompose):
$(logs recompose | tail -n 40)"
[[ $(logs recompose) == *'the api exited 75 to compose a network it left out at start: starting it again'* ]] ||
    fail "no restart of the api that exited 75 is logged"
echo "ok   an api that exits 75 is started again"

start external external -e 'DATABASE_URL=postgres://fiatless_admin@db.invalid/fiatless?sslmode=verify-full' \
    -e 'DATABASE_DSN=postgres://fiatless_runtime@db.invalid/fiatless?sslmode=verify-full' \
    -e 'FIATLESS_MIGRATION_DATABASE_URL=postgres://fiatless_schema_owner@db.invalid/fiatless?sslmode=verify-full'
[[ $(settle external) == exited:* ]] || fail "a start on an unreachable database of its own did not end"
held=$(docker run --rm --network none --entrypoint ls -v "$run-external:/var/lib/fiatless" "$image" -A /var/lib/fiatless)
[[ $held != *postgres* && $(logs external) != *'listening on Unix socket'* ]] ||
    fail "DATABASE_URL set, yet an embedded server started: the volume holds $held"
echo "ok   DATABASE_URL set: no embedded server"
