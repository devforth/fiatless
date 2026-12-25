#!/usr/bin/env bash
#
# omnibus-start.sh <image> — the image run as its quick start runs it, with no network, each case on a fresh volume:
#   0. the console ships without a test or a development tool, so the --omit=dev audit reads all it runs;
#   1. no setting at all turns healthy and /readyz ready, the api takes the console's generated key, and the first
#      console password shows once;
#   2. a stop is ordered, PostgreSQL last, and the start after it keeps every generated secret and shows no password;
#      a start refuses to replace a lost database password, and reset-database-password sets a new one;
#   3. a second container on that volume, and a container with no volume, refuse to start;
#   4. on mainnet, which takes the same defaults and reaches its embedded database over the socket without TLS too, a
#      network left out leaves /readyz degraded and the container healthy: the health check asks /livez; the console
#      holds no seed, and the api not the console's session secret; the first start's TZ is the cluster's time zone;
#      no seed, password or key is on a command line env, setsid or su-exec ran, and nothing runs as PostgreSQL's or the
#      console's user with a seed in its environment;
#   5. an api that exits 75 to compose a network it left out is started again, and any other exit of the api ends the
#      container;
#   6. DATABASE_URL set starts no embedded server, and migrate reads its URL from its environment, not a command line;
#   7. application/deploy/fiatless-cli runs a command in the running container, and beside a stopped one's volume;
#   8. PostgreSQL, the api and the console each run as a user of their own, after a restart too: the console reads
#      neither the api's environment nor its secrets, each generated secret is its one reader's alone, not even the
#      api's own user reads the api's environment, and root follows no link the console or PostgreSQL leaves;
#   9. started as a user other than root, without the capabilities that arrange those users, or on a volume another
#      user owns, it refuses; the api or the console on its own, started as root, runs as fiatless;
#  10. a malformed websocket frame, or an unsubscribe from toString, __proto__ or constructor, from a socket with no
#      session, leaves the console running; a console that exits starts again in place while the api keeps answering
#      /readyz, and neither the api nor PostgreSQL restarts; one that keeps exiting waits 1 s, doubling to a minute.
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

# start <name> <volume or ''> [docker run options...]: detached, with no network, as root, as the quick start runs it,
# its volume in memory and out of swap. A tmpfs volume empties when its last container stops, so a holder mounts it too,
# at a path of its own: the first start still fills it from the image.
start() {
    local name=$1 volume=$2
    shift 2
    names+=("$name")
    local -a mount=()
    [[ -n $volume ]] && mount=(-v "$run-$volume:/var/lib/fiatless")
    if [[ $name == "$volume" ]]; then
        names+=("$name-holder")
        docker volume create --opt type=tmpfs --opt device=tmpfs --opt o=size=2g,noswap "$run-$volume" >/dev/null
        docker run -d --name "$run-$name-holder" --network none -v "$run-$volume:/held" --entrypoint sleep "$image" \
            infinity >/dev/null
    fi
    docker run -d --name "$run-$name" --network none --memory 8g --memory-swap 8g "${mount[@]}" --user 0 "$@" \
        "$image" >/dev/null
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
# pid <name> <pattern>: the oldest process whose command line matches.
pid() { docker exec "$run-$1" pgrep -o -f "$2"; }
# readable <name> <user> <file...>: the files that user can read.
readable() {
    local name=$1 user=$2
    shift 2
    docker exec -u "$user" "$run-$name" sh -c 'for file; do cat -- "$file" >/dev/null 2>&1 && echo "$file"; done
        true' sh "$@"
}

# separated <name>: each part as its own user, and each user reading only its own.
separated() {
    local supervisor database api console uids s=/var/lib/fiatless/secrets leaked
    supervisor=$(pid "$1" '^/bin/bash /usr/local/bin/fiatless-start')
    database=$(pid "$1" '^postgres -D')
    api=$(pid "$1" '^/app/fiatless')
    console=$(pid "$1" '^node src/index.js')
    uids=$(for process in 1 "$supervisor" "$database" "$api" "$console"; do
        docker exec "$run-$1" awk '/^Uid:/ { printf "%s ", $2 }' "/proc/$process/status"
    done)
    [[ $uids == '0 0 70 1000 1001 ' ]] ||
        fail "tini, the supervisor, PostgreSQL, the api and the console run as uids $uids, want 0 0 70 1000 1001"
    [[ $(docker exec "$run-$1" sh -c 'cd /var/lib/fiatless/secrets && stat -c "%n %U %a" *') == "admin-password root 400
adminforth-secret fiatless-console 400
console-api-key fiatless-console 400
console-api-key.sha256 fiatless 400
postgres-password postgres 400
runtime-dsn fiatless 400
runtime-password root 400
schema-owner-password root 400
webhook-signing-key fiatless 400" ]] || fail "a generated secret is not its one reader's alone:
$(docker exec "$run-$1" ls -l /var/lib/fiatless/secrets)"
    leaked=$(readable "$1" fiatless-console /proc/1/environ "/proc/$supervisor/environ" "/proc/$api/environ" \
        "$s/postgres-password" "$s/schema-owner-password" "$s/runtime-dsn" "$s/runtime-password" "$s/admin-password" \
        "$s/webhook-signing-key" "$s/console-api-key.sha256" /var/lib/fiatless/postgres/PG_VERSION)
    [[ -z $leaked ]] || fail "the console's user reads what only the api, PostgreSQL or root may: $leaked"
    leaked=$(docker exec -u fiatless-console "$run-$1" sh -c 'for dir; do ls -- "$dir" >/dev/null 2>&1 &&
        echo "$dir"; done; true' sh /var/lib/fiatless "$s")
    [[ -z $leaked ]] || fail "the console's user lists what is on the volume: $leaked"
    [[ $(readable "$1" fiatless-console "/proc/$console/environ" "$s/console-api-key" "$s/adminforth-secret") == \
        "/proc/$console/environ"$'\n'"$s/console-api-key"$'\n'"$s/adminforth-secret" ]] ||
        fail "the console's user cannot read its own environment and secrets"
    leaked=$(readable "$1" fiatless "/proc/$api/environ" "$s/console-api-key" "$s/adminforth-secret" \
        "$s/postgres-password" "$s/schema-owner-password" "$s/runtime-password" "$s/admin-password" \
        /var/lib/fiatless/postgres/PG_VERSION)
    [[ -z $leaked ]] || fail "the api's own user reads what only the console, PostgreSQL or root may: $leaked"
    [[ $(readable "$1" fiatless "$s/runtime-dsn" "$s/webhook-signing-key" "$s/console-api-key.sha256") == \
        "$s/runtime-dsn"$'\n'"$s/webhook-signing-key"$'\n'"$s/console-api-key.sha256" ]] ||
        fail "the api's user cannot read its own secrets"
}

# Stand-ins for env, setsid and su-exec, ahead of them on PATH: each records its command line, which every process and
# every account on the host reads, then runs the program.
cat >"$work/argv" <<'EOF'
#!/bin/sh
(umask 0 && printf '%s %s\n' "${0##*/}" "$*" >>/tmp/ci-argv)
# The names, never a value, of what a user other than the api's is handed: the program su-exec runs inherits them all.
[ "${0##*/}" != su-exec ] || [ "$1" = fiatless ] || tr '\0' '\n' </proc/$$/environ | sed "s/=.*//;s/^/$1 /" >>/tmp/ci-handed
for dir in /usr/bin /sbin /bin; do [ -x "$dir/${0##*/}" ] && exec "$dir/${0##*/}" "$@"; done
exit 127
EOF
chmod 0755 "$work/argv"
recorded=(-v "$work/argv:/usr/local/sbin/env:ro" -v "$work/argv:/usr/local/sbin/setsid:ro"
    -v "$work/argv:/usr/local/sbin/su-exec:ro")
# argv_holds_none <name> <value>...: the command lines the stand-ins recorded in that container hold none of the values.
argv_holds_none() {
    local name=$1 lines value
    shift
    lines=$(docker cp "$run-$name:/tmp/ci-argv" - | tar -xO)
    [[ $lines == *su-exec* ]] || fail "the $name container recorded no command line: the stand-ins did not run"
    for value; do
        [[ -z $value || $lines != *"$value"* ]] ||
            fail "a secret is on a command line of $(grep -F -- "$value" <<<"$lines" | cut -d' ' -f1 | sort -u | xargs)"
    done
}

shipped=$(docker run --rm --network none --entrypoint sh "$image" -c 'cd /code && ls -d node_modules/tsx \
    node_modules/esbuild node_modules/@esbuild node_modules/@redocly node_modules/typescript 2>/dev/null
    find . -path ./node_modules -prune -o \( -name "*.test.*" -o -name "*.e2e.*" \) -print') || true
[[ -z $shipped ]] || fail "the image ships what only development needs:
$shipped"
echo "ok   the console ships no test and no development tool"

# The console's key joins API_AUTH_KEYS_JSON, which an env file holds with the quotes a shell would strip.
mkdir "$work/keys"
printf 'digest' >"$work/keys/console-api-key.sha256"
refusal=$(docker run --rm --network none --user 0 -v "$work/keys:/var/lib/fiatless/secrets:ro" \
    -e "API_AUTH_KEYS_JSON='[]'" --entrypoint /usr/local/bin/fiatless "$image" version 2>&1) &&
    fail "a quoted API_AUTH_KEYS_JSON was taken: $refusal"
[[ $refusal == *'an env file keeps the quotes'* ]] || fail "the refusal of a quoted API_AUTH_KEYS_JSON names no quotes: $refusal"
echo "ok   a quoted API_AUTH_KEYS_JSON is refused, naming the quotes an env file keeps"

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
separated fresh
echo "ok   PostgreSQL, the api and the console each run as their own user, and each reads only its own"

# What any client that reaches the console's port can send: AdminForth 4.27.4 exited on either.
console=$(pid fresh '^node src/index.js')
docker exec -i "$run-fresh" node --input-type=module - <<'EOF' || fail "the websocket probe did not reach /admin/afws"
import net from "node:net";
import { randomBytes } from "node:crypto";
// Upgrades /admin/afws with no cookie, writes the frames, and ends once the console answered or closed.
const upgraded = (frames) =>
  new Promise((resolve, reject) => {
    const socket = net.connect(3500, "127.0.0.1");
    let heard = "";
    socket.setTimeout(10000, () => reject(new Error("no answer")));
    socket.on("error", reject);
    socket.on("close", () => (heard.startsWith("HTTP/1.1 101") ? resolve() : reject(new Error("closed unanswered"))));
    socket.on("data", (chunk) => {
      if (heard.includes("\r\n\r\n")) return;
      heard += chunk.toString("latin1");
      if (!heard.includes("\r\n\r\n")) return;
      if (!heard.startsWith("HTTP/1.1 101")) return reject(new Error(heard.split("\r\n")[0]));
      for (const frame of frames) socket.write(frame);
      setTimeout(() => socket.end(), 1000);
    });
    socket.write(
      "GET /admin/afws HTTP/1.1\r\nHost: 127.0.0.1:3500\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
        `Sec-WebSocket-Key: ${randomBytes(16).toString("base64")}\r\nSec-WebSocket-Version: 13\r\n\r\n`,
    );
  });
// A client's text frame, masked as the protocol asks of a client.
const text = (message) => {
  const payload = Buffer.from(message);
  const mask = randomBytes(4);
  return Buffer.concat([Buffer.from([0x81, 0x80 | payload.length]), mask, payload.map((byte, at) => byte ^ mask[at % 4])]);
};
// An unmasked frame, which ws refuses with an error event.
await upgraded([Buffer.from([0x81, 0x01, 0x41])]);
await upgraded(["toString", "__proto__", "constructor"].map((topic) => text(JSON.stringify({ type: "unsubscribe", topic }))));
EOF
sleep 2
[[ $(pid fresh '^node src/index.js' || true) == "$console" ]] ||
    fail "a malformed frame or an unsubscribe from toString, with no session, ended the console: $(logs fresh | tail -n 20)"
echo "ok   a malformed websocket frame, or an unsubscribe from Object.prototype's names, leaves the console running"

api=$(pid fresh '^/app/fiatless')
database=$(pid fresh '^postgres -D')
docker exec "$run-fresh" kill -KILL "$console"
[[ $(readyz fresh) == *'"status":"ready"'* ]] || fail "with the console down, the api's /readyz is not ready: $(readyz fresh)"
again=
for _ in $(seq 60); do
    again=$(pid fresh '^node src/index.js' || true)
    [[ -n $again && $again != "$console" ]] &&
        docker exec "$run-fresh" wget -q -T 4 -O /dev/null http://127.0.0.1:3500/admin && break
    again=
    sleep 2
done
[[ -n $again ]] || fail "the console did not start again after it exited: $(logs fresh | tail -n 20)"
[[ $(pid fresh '^/app/fiatless') == "$api" && $(pid fresh '^postgres -D') == "$database" ]] ||
    fail "the console's exit restarted the api or PostgreSQL"
[[ $(logs fresh) == *'the console exited with code 137: starting it again in 1 s; the api and PostgreSQL keep running'* ]] ||
    fail "the console's restart is not logged: $(logs fresh | tail -n 20)"
[[ $(settle fresh) == healthy ]] || fail "after the console started again the container is $(state fresh)"
echo "ok   a console that exits starts again in place, and the api and PostgreSQL keep running"

before=$(secrets fresh)
start second fresh
[[ $(settle second) == exited:1 && $(logs second) == *'another container is running on this volume'* ]] ||
    fail "a second container on a volume in use started: $(logs second | tail -n 5)"
start bare ''
[[ $(settle bare) == exited:1 && $(logs bare) == *'nothing is mounted at /var/lib/fiatless'* ]] ||
    fail "a container with no volume started: $(logs bare | tail -n 5)"
echo "ok   a second container on the volume, and one with no volume, refuse to start"
start nonroot nonroot --user fiatless
[[ $(settle nonroot) == exited:1 && $(logs nonroot) == *'start it with --user 0'* ]] ||
    fail "a container started as fiatless did not refuse to run every part as one user: $(logs nonroot | tail -n 5)"
start capless capless --cap-drop ALL
[[ $(settle capless) == exited:1 && $(logs capless) == *'needs the capabilities'* ]] ||
    fail "a container without the capabilities to start each part as its own user did not refuse:
$(logs capless | tail -n 5)"
echo "ok   started as another user than root, or without its capabilities, it refuses"
# Each part on its own, started as root, as a stand-in that prints its user.
printf '#!/bin/sh\nid -un\n' >"$work/whoami"
chmod 0755 "$work/whoami"
for part in api:/app/fiatless console:/usr/local/bin/admin-start; do
    user=$(docker run --rm --network none --user 0 -v "$work/whoami:${part#*:}:ro" "$image" "${part%%:*}")
    [[ $user == fiatless ]] || fail "the ${part%%:*} on its own, started as root, runs as $user, want fiatless"
done
echo "ok   the api and the console on their own, started as root, run as fiatless"

# What a console broken into could leave for the root of the next start to follow.
docker exec -u fiatless-console "$run-fresh" ln -s /usr/local/bin/fiatless-start /code/.adminforth/start
stopped=$(($(logs fresh | wc -l) + 1))
docker stop -t 60 "$run-fresh" >/dev/null
console=$(line fresh 'fiatless-start: stopping the console' "$stopped")
api=$(line fresh 'fiatless-start: stopping the api' "$stopped")
database=$(line fresh 'fiatless-start: stopping PostgreSQL' "$stopped")
down=$(line fresh 'database system is shut down' "$stopped")
# The api logs to stdout, the rest to stderr, which docker may interleave out of order: the api's drain is its own line
# and no kill of it.
[[ -n $console && -n $api && -n $database && -n $down && $console -lt $api && $api -lt $database &&
    $database -lt $down && $(logs fresh | tail -n +"$stopped") == *'"msg":"Shutdown complete"'* &&
    $(logs fresh | tail -n +"$stopped") != *'did not stop within'* ]] ||
    fail "the stop is not the console, the api, then PostgreSQL:
$(logs fresh | tail -n +"$stopped")"
[[ $(state fresh) == exited:0 ]] || fail "a stop ended the container as $(state fresh), want exited:0"
[[ $(FIATLESS_CONTAINER=$run-fresh FIATLESS_ENV_FILE=/dev/null "$cli" history 2>&1) == *'no active deposit wallets exist yet'* ]] ||
    fail "fiatless-cli did not run a command beside the stopped container's volume"
# volume <name> <command>: a shell in the volume, as root, with nothing started.
volume() {
    docker run --rm --network none --user 0 --entrypoint sh -v "$run-$1:/var/lib/fiatless" -w /var/lib/fiatless \
        "$image" -c "$2"
}
# The volume as an image that ran every part as fiatless left it: refused, until it is root's as the refusal says.
volume fresh 'rm secrets/console-api-key.sha256 && chown -R fiatless:fiatless . && chmod 0700 . secrets &&
    chmod 0600 secrets/*'
docker start "$run-fresh" >/dev/null
[[ $(settle fresh) == exited:1 && $(logs fresh) == *'as an image that ran every part as one user left them'* ]] ||
    fail "a start on a volume another user owns did not refuse: $(logs fresh | tail -n 5)"
volume fresh 'chown -R 0:0 . && chown -R 70:70 postgres'
docker start "$run-fresh" >/dev/null
[[ $(settle fresh) == healthy ]] || fail "a restart is $(state fresh):
$(logs fresh | tail -n 40)"
[[ $(secrets fresh) == "$before" ]] || fail "a restart changed the generated secrets"
[[ $(logs fresh | grep -c '  password: ') == 1 ]] || fail "a restart showed the first password again"
separated fresh
[[ $(docker exec "$run-fresh" stat -c %U /usr/local/bin/fiatless-start) == root ]] ||
    fail "the start followed the console's link and gave its own script away"
echo "ok   a stop is ordered, PostgreSQL last; a restart keeps the generated secrets, each part's user and root's own" \
    "files, and shows no password; on a volume another user owns it refuses until the volume is root's"
[[ $(FIATLESS_CONTAINER=$run-fresh "$cli" history 2>&1) == *'no active deposit wallets exist yet'* ]] ||
    fail "fiatless-cli did not run a command in the running container"
echo "ok   fiatless-cli runs a command in the running container and beside a stopped one's volume"

# The cluster keeps its superuser's first password: a start writes none in place of a lost one, and only
# reset-database-password, on the stopped volume, sets a new one; the other secrets stay.
docker stop -t 60 "$run-fresh" >/dev/null
others=$(volume fresh 'cd secrets && ls | grep -vx postgres-password | xargs cat | sha256sum')
volume fresh 'rm secrets/postgres-password'
docker start "$run-fresh" >/dev/null
[[ $(settle fresh) == exited:1 && $(logs fresh) == *'reset-database-password'* ]] ||
    fail "a start on a volume that lost its database password did not refuse: $(logs fresh | tail -n 5)"
[[ -z $(volume fresh 'ls secrets/postgres-password 2>/dev/null') ]] || fail "the refused start wrote a new database password"
docker run --rm --network none --user 0 -v "$run-fresh:/var/lib/fiatless" "$image" reset-database-password >/dev/null 2>&1 ||
    fail "reset-database-password failed on a stopped volume"
docker start "$run-fresh" >/dev/null
[[ $(settle fresh) == healthy ]] || fail "after reset-database-password the start is $(state fresh):
$(logs fresh | tail -n 40)"
[[ $(volume fresh 'cd secrets && ls | grep -vx postgres-password | xargs cat | sha256sum') == "$others" ]] ||
    fail "reset-database-password changed another secret"
separated fresh
echo "ok   a start refuses to replace a lost database password; reset-database-password sets one and keeps the rest"

# PostgreSQL's directory is its own: what it links there is read as postgres, never as root.
owner=$(docker exec "$run-fresh" cat /var/lib/fiatless/secrets/schema-owner-password)
docker exec -u postgres "$run-fresh" ln -sf /var/lib/fiatless/secrets/schema-owner-password \
    /var/lib/fiatless/postgres/PG_VERSION
docker restart -t 60 "$run-fresh" >/dev/null
[[ $(settle fresh) == exited:* ]] || fail "a start whose PG_VERSION links elsewhere is $(state fresh), want refused"
[[ -n $owner && $(logs fresh) != *"$owner"* ]] || fail "the start read a secret through PostgreSQL's link into its log"
echo "ok   a link PostgreSQL leaves in its directory is not read as root"

session=$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
# TRON.WALLET_MNEMONIC is a name bash takes as no variable and still passes on.
start leftout leftout -e MODE=mainnet -e TRON_WALLET_MNEMONIC=fiatless-ci-not-a-seed -e "ADMINFORTH_SECRET=$session" \
    -e TZ=Europe/Paris -e TRON.WALLET_MNEMONIC=fiatless-ci-not-a-seed "${recorded[@]}"
[[ $(settle leftout) == healthy ]] || fail "a network left out on mainnet made the container $(state leftout), want healthy:
$(logs leftout | tail -n 40)"
mapfile -t generated < <(docker exec "$run-leftout" sh -c 'for file in /var/lib/fiatless/secrets/*; do cat "$file"; echo; done')
argv_holds_none leftout "$session" fiatless-ci-not-a-seed "${generated[@]}"
echo "ok   no seed, password or key is on a command line the start ran"
handed=$(docker cp "$run-leftout:/tmp/ci-handed" - | tar -xO)
[[ $handed == *'postgres PATH'* && $handed == *'fiatless-console PATH'* ]] ||
    fail "the start handed PostgreSQL's or the console's user no environment: the stand-ins did not see it"
[[ $handed != *MNEMONIC* ]] || fail "the start ran a command with a seed in its environment as:
$(grep MNEMONIC <<<"$handed" | sort | uniq -c)"
echo "ok   no command the start runs as PostgreSQL's or the console's user holds a seed"
[[ $(readyz leftout) == *' 503 '* ]] || fail "a network left out, yet /readyz answers: $(readyz leftout)"
echo "ok   mainnet with a network left out: /readyz degraded, the container healthy"
zone=$(docker exec "$run-leftout" sh -c 'PGPASSWORD=$(cat /var/lib/fiatless/secrets/postgres-password) \
    psql -h /run/fiatless -U postgres -d postgres -XAtc "SHOW timezone"')
[[ $zone == Europe/Paris ]] || fail "the cluster a first start made with TZ=Europe/Paris keeps time in $zone"
echo "ok   the first start's TZ is the cluster's time zone"
# The names each process was started with, never a value; privileged, as only CAP_SYS_PTRACE reads another user's.
names() {
    docker exec --privileged "$run-leftout" sh -c "tr '\0' '\n' </proc/\$(pgrep -o -f '$1')/environ | cut -d= -f1"
}
[[ $(names 'node src/index.js') != *MNEMONIC* ]] || fail "the console process holds a seed setting"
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

# The console's restart is the console's alone: any other exit of the api still ends the container.
printf '#!/bin/sh\nexit 1\n' >"$work/exits-1"
printf '#!/bin/sh\nexit 3\n' >"$work/exits-3"
chmod 0755 "$work/exits-1" "$work/exits-3"
start apiexit apiexit -v "$work/exits-1:/usr/local/bin/fiatless:ro"
[[ $(settle apiexit) == exited:1 && $(logs apiexit) == *'the api exited with code 1: stopping the rest'* ]] ||
    fail "an api that exited 1 did not end the container: $(logs apiexit | tail -n 10)"
echo "ok   an api that exits for any other reason ends the container"
start crashloop crashloop -v "$work/exits-3:/usr/local/bin/admin-start:ro"
waits=
for _ in $(seq 90); do
    waits=$(logs crashloop | sed -n 's/.*the console exited with code 3: starting it again in \([0-9]*\) s.*/\1/p' | xargs)
    [[ $waits == '1 2 4 8 16 32 60'* ]] && break
    sleep 2
done
[[ $waits == '1 2 4 8 16 32 60'* ]] || fail "a console that keeps exiting waited $waits s between starts, want 1 2 4 ... 60"
[[ $(state crashloop) != exited:* && $(readyz crashloop) == *'"status":"ready"'* ]] ||
    fail "a console that keeps exiting took the api down: $(state crashloop) $(readyz crashloop)"
echo "ok   a console that keeps exiting waits 1 s, doubling to a minute, and the api keeps answering"

password=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
start external external -e "DATABASE_URL=postgres://fiatless_admin:$password@db.invalid/fiatless?sslmode=verify-full" \
    -e "DATABASE_DSN=postgres://fiatless_runtime:$password@db.invalid/fiatless?sslmode=verify-full" \
    -e "FIATLESS_MIGRATION_DATABASE_URL=postgres://fiatless_schema_owner:$password@db.invalid/fiatless?sslmode=verify-full" \
    "${recorded[@]}"
[[ $(settle external) == exited:* ]] || fail "a start on an unreachable database of its own did not end"
[[ $(logs external) == *"FIATLESS_MIGRATION_DATABASE_URL's host does not resolve"* ]] ||
    fail "migrate did not read the schema owner's URL from its environment: $(logs external | tail -n 5)"
argv_holds_none external "$password"
echo "ok   migrate reads its own database's URL from its environment, on no command line"
held=$(docker run --rm --network none --user 0 --entrypoint ls -v "$run-external:/var/lib/fiatless" "$image" \
    -A /var/lib/fiatless)
[[ $held == *secrets* && $held != *postgres* && $(logs external) != *'listening on Unix socket'* ]] ||
    fail "DATABASE_URL set, yet an embedded server started: the volume holds $held"
echo "ok   DATABASE_URL set: no embedded server"
