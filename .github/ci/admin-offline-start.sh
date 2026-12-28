#!/usr/bin/env bash
#
# admin-offline-start.sh <fiatless image> [docker run options...] — the image's console starts with no network but its
# database's loopback, under the production composition's read_only, tmpfs, cap_drop and security_opt, on testnet, on
# mainnet and with the assistant, each under the one admission rule, and must turn healthy. Its SPA ships built, so a
# start that would run npm refuses instead. The options go to every console run. The same image's migrate job, run as
# the composition runs it, builds the schema, and its api, started so too, with no probe, must answer /livez, keep every
# process in its container, a command run there included, from a host process of its own uid, and stop on SIGTERM.
set -euo pipefail

image=${1:?usage: admin-offline-start.sh <fiatless image> [docker run options...]}
shift
options=("$@")
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
postgres=$(sed -n 's/^[[:space:]]*PostgresImage = "\(postgres:[^"]*\)"$/\1/p' "$root/application/backend/internal/testutil/db.go")
[[ -n $postgres ]] || { echo "no PostgresImage in internal/testutil/db.go" >&2; exit 1; }
run=fiatless-offline-$$
work=$(mktemp -d)
password=$(openssl rand -hex 16)
cleanup() { docker rm -fv "$run-admin" "$run-api" "$run-pg" "$run-watch" >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT

# isolation <service> <options> <words>: how the production composition runs the service, from its fixture inputs: its
# isolation, probe and entrypoint as docker run options, and the words after the image, the command and any entrypoint
# word past the first.
isolation() {
    local -n into=$2 words=$3
    local spec value
    spec=$(cd "$root/application/deploy/production" &&
        docker compose --env-file fixture.env -f compose.yml config --format json | jq -c ".services.$1")
    into=()
    [[ $(jq -r '.read_only' <<<"$spec") == true ]] && into+=(--read-only)
    while read -r value; do into+=(--tmpfs "$value"); done < <(jq -r '.tmpfs[]?' <<<"$spec")
    while read -r value; do into+=(--cap-drop "$value"); done < <(jq -r '.cap_drop[]?' <<<"$spec")
    while read -r value; do into+=(--security-opt "$value"); done < <(jq -r '.security_opt[]?' <<<"$spec")
    [[ $(jq -r '.healthcheck.disable' <<<"$spec") == true ]] && into+=(--no-healthcheck)
    value=$(jq -r '.entrypoint[0] // empty' <<<"$spec")
    [[ -z $value ]] || into+=(--entrypoint "$value")
    value=$(jq -r '.init | select(. != null)' <<<"$spec")
    [[ -z $value ]] || into+=(--init="$value")
    mapfile -t words < <(jq -r '(.entrypoint // [])[1:] + (.command // []) | .[]' <<<"$spec")
}
isolation admin flags console_words
echo "the console runs with: ${flags[*]}"

# A namespace whose only interface is loopback: the console joins it, so it reaches the database and nothing else.
# The data is in memory, which equal limits keep out of swap.
docker run -d --name "$run-pg" --network none --tmpfs /var/lib/postgresql:rw --memory 8g --memory-swap 8g \
    -e POSTGRES_USER=bootstrap -e POSTGRES_PASSWORD="$password" -e POSTGRES_DB=postgres "$postgres" >/dev/null
for _ in $(seq 60); do
    docker exec "$run-pg" pg_isready -q -h 127.0.0.1 -U bootstrap -d postgres 2>/dev/null && break
    sleep 1
done
psql() { docker exec -e PGPASSWORD="$password" "$run-pg" psql -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -U bootstrap "$@"; }

# TLS under a CA of the run's own: both modes take the database over sslmode=verify-full only.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=offline start CA" \
    -keyout "$work/ca.key" -out "$work/ca.pem" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=localhost" -keyout "$work/server.key" -out "$work/server.csr" 2>/dev/null
openssl x509 -req -in "$work/server.csr" -CA "$work/ca.pem" -CAkey "$work/ca.key" -CAcreateserial -days 1 \
    -extfile <(printf 'subjectAltName=DNS:localhost\n') -out "$work/server.crt" 2>/dev/null
# Not under the data's tmpfs, where docker cp writes nothing.
docker cp "$work/server.crt" "$run-pg:/server.crt" >/dev/null
docker cp "$work/server.key" "$run-pg:/server.key" >/dev/null
docker exec "$run-pg" sh -c 'chown postgres:postgres /server.* && chmod 0600 /server.key'
psql -d postgres -c "ALTER SYSTEM SET ssl_cert_file = '/server.crt'" \
    -c "ALTER SYSTEM SET ssl_key_file = '/server.key'" -c "ALTER SYSTEM SET ssl = on" \
    -c "SELECT pg_reload_conf()" >/dev/null
mkdir -m 0755 "$work/secrets"
cp "$work/ca.pem" "$work/secrets/database-ca.pem"
printf '*:*:*:*:%s\n' "$password" >"$work/secrets/pgpass"
chmod 0644 "$work/secrets/database-ca.pem" "$work/secrets/pgpass"

docker cp "$root/application/deploy/bootstrap-db-roles.sh" "$run-pg:/tmp/bootstrap.sh" >/dev/null
docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true -e FIATLESS_SCHEMA_OWNER_PASSWORD="$password" \
    -e FIATLESS_RUNTIME_PASSWORD="$password" -e FIATLESS_ADMIN_PASSWORD="$password" -e POSTGRES_DB=fiatless \
    -e PGHOST=127.0.0.1 -e PGUSER=bootstrap -e PGPASSWORD="$password" "$run-pg" sh /tmp/bootstrap.sh >/dev/null
# The migrate job as the composition runs it, its environment and words included, with this run's database in place of
# the fixture's: its DSN from the database-url file in its own secrets, never on its command line, and the password from
# the passfile beside it, as production.env.reference shows.
isolation migrate migrate_flags migrate_words
mapfile -t migrate_env < <(cd "$root/application/deploy/production" &&
    docker compose --env-file fixture.env -f compose.yml config --format json |
    jq -r '.services.migrate.environment // {} | to_entries[] | "--env=\(.key)=\(.value)"')
cp -a "$work/secrets" "$work/migrate"
secrets=/run/secrets/fiatless_migrate
echo "postgres://fiatless_schema_owner@localhost:5432/fiatless?sslmode=verify-full&passfile=$secrets/pgpass&sslrootcert=$secrets/database-ca.pem" \
    >"$work/migrate/database-url"
chmod 0644 "$work/migrate/database-url"
docker run --rm --network "container:$run-pg" "${migrate_flags[@]}" "${migrate_env[@]}" \
    -v "$work/migrate:$secrets:ro" "$image" "${migrate_words[@]}" >/dev/null

start() {
    local name=$1 mode=$2 status logs
    local url="postgres://fiatless_admin:$password@localhost:5432/fiatless?sslmode=verify-full&sslrootcert=/run/secrets/fiatless_admin/database-ca.pem"
    shift 2
    docker run -d --name "$run-admin" --network "container:$run-pg" "${flags[@]}" \
        -v "$work/secrets:/run/secrets/fiatless_admin:ro" -e MODE="$mode" -e DATABASE_URL="$url" \
        -e ADMINFORTH_SECRET="$(openssl rand -hex 32)" -e ADMINFORTH_BOOTSTRAP_EMAIL=owner@offline-start.invalid \
        -e ADMINFORTH_BOOTSTRAP_PASSWORD="$(openssl rand -hex 24)" -e ADMINFORTH_CLIENT_IP_HEADER=X-Offline-Client-Ip \
        -e CONSOLE_CSP_REPORT_ONLY=0 -e FIATLESS_BASE_URL=http://127.0.0.1:8080 -e FIATLESS_API_KEY="$password" \
        "$@" "${options[@]}" "$image" "${console_words[@]}" >/dev/null
    status=starting
    for _ in $(seq 150); do
        status=$(docker inspect -f '{{if .State.Running}}{{.State.Health.Status}}{{else}}exited{{end}}' "$run-admin")
        [[ $status == healthy || $status == exited ]] && break
        sleep 2
    done
    # Docker writes the log on its own time: a healthy console's line, printed before it listens, can still be missing.
    for _ in $(seq 30); do
        logs=$(docker logs "$run-admin" 2>&1)
        [[ $status == healthy && $logs != *'Skipping AdminForth SPA bundling'* ]] || break
        sleep 1
    done
    if [[ $status != healthy || $logs != *'Skipping AdminForth SPA bundling'* ]]; then
        printf 'FAIL %s: the console is %s; it must serve the SPA it shipped, offline:\n%s\n' "$name" "$status" \
            "$(tail -n 40 <<<"$logs")" >&2
        return 1
    fi
    echo "ok   $name: healthy with no network, its SPA served as the image built it"
    docker rm -fv "$run-admin" >/dev/null
}

start testnet testnet
start mainnet mainnet
# A key turns the assistant on, which serves the image's other SPA; no model is asked anything at start.
start "mainnet with the assistant" mainnet -e ANTHROPIC_API_KEY=offline-start-not-a-key

# The api as the composition starts it, /app/fiatless as PID 1 with no command and no probe. It is asked for /livez
# from the database's container, which shares its loopback, so nothing runs in the api's own.
isolation api api_flags api_words
echo "the api runs with: ${api_flags[*]} <image> ${api_words[*]}"
secrets=/run/secrets/fiatless_api
docker run -d --name "$run-api" --network "container:$run-pg" "${api_flags[@]}" \
    -v "$work/secrets:$secrets:ro" -e MODE=testnet \
    -e "DATABASE_DSN=postgres://fiatless_runtime@localhost:5432/fiatless?sslmode=verify-full&passfile=$secrets/pgpass&sslrootcert=$secrets/database-ca.pem" \
    -e "API_AUTH_KEYS_JSON=[{\"id\":\"offline-start\",\"sha256\":\"$(openssl rand -hex 32)\",\"scopes\":[\"ledger:read\"]}]" \
    -e WEBHOOK_SIGNING_KEY="$(openssl rand 32 | base64 | tr '+/' '-_' | tr -d '=\n')" "$image" "${api_words[@]}" >/dev/null
status=starting
for _ in $(seq 150); do
    docker exec "$run-pg" wget -q -T 4 -O /dev/null http://127.0.0.1:8080/livez 2>/dev/null && { status=serving; break; }
    [[ $(docker inspect -f '{{.State.Running}}' "$run-api") == true ]] || { status=exited; break; }
    sleep 2
done
if [[ $status != serving ]]; then
    printf 'FAIL the api: it is %s under its isolation; it must answer /livez:\n%s\n' "$status" \
        "$(docker logs "$run-api" 2>&1 | tail -n 40)" >&2
    exit 1
fi
echo "ok   the api: answers /livez under its isolation, with no network"

# watch <host pid> <seconds>: as a host process of uid 1000 with no capability, polls every process in that pid's
# cgroup, so in its container: a probe and a docker exec too, which live milliseconds. Prints each command line it
# sees, then each process it read the environment or a secret file of, with every command line that pid showed: a read
# can land while exec swaps runc init for the program, before the new command line is in place.
watch() {
    docker run -d --name "$run-watch" --pid=host --cgroupns=host --user 1000:1000 --cap-drop ALL \
        --security-opt no-new-privileges:true --network none --entrypoint bash "$image" -c '
        procs=/sys/fs/cgroup$(sed -n "s/^0:://p" "/proc/$1/cgroup")/cgroup.procs
        declare -A seen names got reads
        echo watching
        end=$((SECONDS + $2))
        while ((SECONDS < end)) && mapfile -t pids 2>/dev/null <"$procs"; do
            for pid in "${pids[@]}"; do
                argv=()
                mapfile -d "" -t argv 2>/dev/null <"/proc/$pid/cmdline"
                if ((${#argv[@]})); then
                    seen[${argv[*]}]=1
                    [[ "${names[$pid]:-} |" == *" | ${argv[*]} |"* ]] || names[$pid]+=" | ${argv[*]}"
                fi
                for path in environ root/run/secrets/fiatless_api/database-ca.pem; do
                    [[ -z ${got[$pid $path]:-} ]] || continue
                    { read -r -d "" -n 1 _ <"/proc/$pid/$path"; } 2>/dev/null && got[$pid $path]=1 && reads[$pid]+=" $path"
                done
            done
        done
        printf "seen %s\n" "${!seen[@]}"
        for pid in "${!reads[@]}"; do echo "read${reads[$pid]} of pid $pid${names[$pid]:-}"; done' watch "$1" "$2" \
        >/dev/null
    for _ in $(seq 100); do
        [[ $(docker logs "$run-watch" 2>&1) == watching* ]] && return 0
        sleep 0.2
    done
    echo "FAIL the reader did not start: $(docker logs "$run-watch" 2>&1)" >&2
    exit 1
}
# Two probe intervals of the image's (15 s), a documented command through fiatless-cli, then the control: a readable
# binary run the same way, whose process stays dumpable, so a reader that reads nothing fails here.
control='/bin/busybox sleep 1'
watch "$(docker inspect -f '{{.State.Pid}}' "$run-api")" 32
FIATLESS_CONTAINER=$run-api "$root/application/deploy/fiatless-cli" recovery-status >/dev/null ||
    { echo "FAIL fiatless-cli recovery-status did not run in the api's container" >&2; exit 1; }
docker exec "$run-api" /bin/busybox sleep 1
docker wait "$run-watch" >/dev/null
watched=$(docker logs "$run-watch" 2>&1)
grep -qE "^read ([^ ]+ )*environ ([^ ]+ )*of pid [0-9]+ .*\| $control( \||$)" <<<"$watched" ||
    { printf 'FAIL the reader did not read the control, so its silence proves nothing:\n%s\n' "$watched" >&2; exit 1; }
grep -qx 'seen /app/fiatless' <<<"$watched" && grep -qx 'seen /app/fiatless recovery-status' <<<"$watched" ||
    { printf 'FAIL the reader did not see the api and the command:\n%s\n' "$watched" >&2; exit 1; }
read=$(grep '^read ' <<<"$watched" | grep -vE " \| $control( \||$)" || true)
[[ -z $read ]] ||
    { printf 'FAIL a host process of uid 1000 reads what runs in the api container:\n%s\n' "$read" >&2; exit 1; }
echo "ok   a host process of the api's uid, polling its container, reads neither the api nor a command, and reads the control"
sed 's/^/       /' <<<"$watched"
# PID 1 has no default action for SIGTERM: only the api's own handler stops it.
docker stop -t 30 "$run-api" >/dev/null
read=$(docker inspect -f '{{.State.ExitCode}}' "$run-api")
[[ $read == 0 && $(docker logs "$run-api" 2>&1) == *'"msg":"Shutdown complete"'* ]] || {
    printf 'FAIL the api did not stop on SIGTERM: exit %s\n%s\n' "$read" "$(docker logs "$run-api" 2>&1 | tail -n 5)" >&2
    exit 1
}
echo "ok   the api stops on SIGTERM, drained, with code 0"
