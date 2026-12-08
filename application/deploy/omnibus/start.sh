#!/bin/bash
#
# fiatless-start, the image's entrypoint (under tini, which reaps for it):
#
#   (nothing)      everything in this container: PostgreSQL 19 on the volume at /var/lib/fiatless, its roles,
#                  fiatless migrate, the api and the console, started in that order and stopped in reverse, PostgreSQL
#                  last. DATABASE_URL set means your own database: no PostgreSQL starts here. A setting you leave unset
#                  that an install needs (the database roles' passwords, WEBHOOK_SIGNING_KEY, ADMINFORTH_SECRET, the
#                  console's key) is generated once on the volume and never printed. An api that exits 75, to compose
#                  a network it left out at start, starts again; any other exit stops the rest and ends the container.
#   api | console  that one service, as the production composition runs each in its own container
#   <command>      a fiatless command (fiatless help); on a stopped install's volume its database runs for the command
#
# Neither the api nor the console reads the Host header, and neither needs to: every api route but /livez, /readyz and
# the icons under /static takes a key this install generated or its operator made, and the console's session cookie
# goes only to the name the browser signed in at, so a page that rebinds its own name to this host can call nothing.
set -euo pipefail
umask 077

readonly data=/var/lib/fiatless run=/run/fiatless
readonly secrets=$data/secrets pgdata=$data/postgres major=19

say() { printf 'fiatless-start: %s\n' "$*" >&2; }
refuse() {
    say "$*"
    exit 1
}

# NAME and NAME_FILE both empty.
unset_setting() {
    local file=$1_FILE
    [[ -z ${!1:-} && -z ${!file:-} ]]
}

# NAME's value, or the content of the file NAME_FILE names.
setting() {
    local file=$1_FILE
    if [[ -n ${!file:-} ]]; then cat -- "${!file}"; else printf '%s' "${!1:-}"; fi
}

hex() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }
base64url() { head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n'; }

# The path of a value generated once on the volume; its name is logged, never its value.
secret() {
    local file=$secrets/$1
    if [[ ! -s $file ]]; then
        mkdir -p "$secrets"
        "$2" >"$file.new"
        mv "$file.new" "$file"
        say "generated ${1//-/ } on the volume"
    fi
    printf '%s' "$file"
}

mounted() { awk -v dir="$data" '$5 == dir { found = 1 } END { exit !found }' /proc/self/mountinfo; }

# One container per volume: two PostgreSQL servers on one data directory corrupt it, and neither can see the other's
# lock from another container. Children inherit descriptor 9, so the claim lasts until the last of them exits.
claim_volume() {
    mounted || refuse "nothing is mounted at $data, so the database and the secrets generated for it would go with this" \
        "container: run it with -v fiatless-data:$data"
    [[ -w $data ]] || refuse "$data is not writable by uid $(id -u): use a named volume, or a directory owned by $(id -u):$(id -g)"
    exec 9>"$data/.lock"
    flock -n 9 || refuse "another container is running on this volume: stop it first, or run a command in it with" \
        "docker exec <container> fiatless <command>"
}

embedded() { unset_setting DATABASE_URL; }

pg_pid=
start_database() {
    local password version
    password=$(secret postgres-password hex)
    if [[ ! -s $pgdata/PG_VERSION ]]; then
        say "creating the database cluster"
        rm -rf "$pgdata.new"
        # Into a new directory first: a start cut off part way leaves no cluster that cannot start.
        initdb --pgdata="$pgdata.new" --username=postgres --pwfile="$password" --encoding=UTF8 \
            --auth-local=scram-sha-256 --auth-host=reject >/dev/null
        mv "$pgdata.new" "$pgdata"
    fi
    version=$(<"$pgdata/PG_VERSION")
    [[ $version == "$major" ]] || refuse "the volume holds a PostgreSQL $version database and this image runs $major:" \
        "upgrade it (pg_dump from the old image, pg_restore into this one) before starting"
    # The volume's claim shows no server runs on it, so a pid file is what a killed container left.
    rm -f "$pgdata/postmaster.pid"
    # The socket alone, which never leaves the container: no TCP listener, so no TLS to configure.
    setsid env -i PATH="$PATH" LANG="$LANG" postgres -D "$pgdata" -c listen_addresses= \
        -c unix_socket_directories="$run" -c unix_socket_permissions=0700 -c jit=off &
    pg_pid=$!
    # Recovery after an unclean stop replays the WAL first: a short bound would cut it at every restart.
    for _ in $(seq 3600); do
        pg_isready -q -h "$run" -U postgres -d postgres && return 0
        kill -0 "$pg_pid" 2>/dev/null || refuse "PostgreSQL stopped while starting: the lines above say why"
        sleep 0.25
    done
    refuse "PostgreSQL did not accept connections within 15 minutes"
}

# Its roles and database, each run: the role passwords are the volume's.
bootstrap_roles() {
    env -i PATH="$PATH" PGHOST="$run" PGUSER=postgres PGDATABASE=postgres POSTGRES_DB=fiatless \
        PGPASSWORD="$(<"$(secret postgres-password hex)")" FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
        FIATLESS_SCHEMA_OWNER_PASSWORD="$(<"$(secret schema-owner-password hex)")" \
        FIATLESS_RUNTIME_PASSWORD="$(<"$(secret runtime-password hex)")" \
        FIATLESS_ADMIN_PASSWORD="$(<"$(secret admin-password hex)")" \
        setsid sh /usr/local/lib/fiatless/bootstrap-db-roles.sh >/dev/null
}

migrate() {
    if embedded; then
        env -i PATH="$PATH" PGPASSWORD="$(<"$(secret schema-owner-password hex)")" setsid /app/fiatless migrate \
            -database "host=$run dbname=fiatless user=fiatless_schema_owner" up
    else
        env -i PATH="$PATH" setsid /app/fiatless migrate -database "$(setting FIATLESS_MIGRATION_DATABASE_URL)" up
    fi
}

# The console's settings stay out of the api, and migrate's with them.
api_pid=
start_api() {
    local -a drop=()
    local name
    for name in $(compgen -e); do
        case $name in
        DATABASE_URL | DATABASE_URL_FILE | FIATLESS_MIGRATION_DATABASE_URL | FIATLESS_MIGRATION_DATABASE_URL_FILE | \
            FIATLESS_BASE_URL | ADMINFORTH_* | CONSOLE_* | ANTHROPIC_API_KEY* | OPENAI_API_KEY*) drop+=(-u "$name") ;;
        esac
    done
    # /usr/local/bin/fiatless adds what the volume generated, as it does for a command run with docker exec.
    setsid env "${drop[@]}" MODE="$mode" /usr/local/bin/fiatless &
    api_pid=$!
}

# Only what the console reads: no seed or node setting reaches it.
console_pid=
start_console() {
    local -a settings=(PATH="$PATH" NODE_ENV=production MODE="$mode" FIATLESS_BASE_URL="http://127.0.0.1:${PORT:-8080}")
    local name
    for name in $(compgen -e); do
        case $name in
        ADMINFORTH_* | CONSOLE_* | ANTHROPIC_API_KEY | ANTHROPIC_API_KEY_FILE | OPENAI_API_KEY | OPENAI_API_KEY_FILE | \
            FIATLESS_API_KEY | FIATLESS_API_KEY_FILE | TZ | HTTP_PROXY | HTTPS_PROXY | NO_PROXY | http_proxy | \
            https_proxy | no_proxy) settings+=("$name=${!name}") ;;
        esac
    done
    if embedded; then
        settings+=("DATABASE_URL=postgres://fiatless_admin:$(<"$(secret admin-password hex)")@localhost/fiatless?host=$run")
    else
        [[ -n ${DATABASE_URL:-} ]] && settings+=("DATABASE_URL=$DATABASE_URL")
        [[ -n ${DATABASE_URL_FILE:-} ]] && settings+=("DATABASE_URL_FILE=$DATABASE_URL_FILE")
    fi
    unset_setting ADMINFORTH_SECRET && settings+=("ADMINFORTH_SECRET_FILE=$(secret adminforth-secret hex)")
    unset_setting FIATLESS_API_KEY && settings+=("FIATLESS_API_KEY_FILE=$(secret console-api-key hex)")
    setsid env -i "${settings[@]}" /usr/local/bin/admin-start &
    console_pid=$!
}

# stop <pid> <seconds> <signal> <name>: the signal, then a kill once the seconds pass.
stop() {
    local pid=$1 seconds=$2 signal=$3 name=$4 tick
    [[ -n $pid ]] && kill -0 "$pid" 2>/dev/null || return 0
    say "stopping $name"
    kill -s "$signal" "$pid" 2>/dev/null || true
    for ((tick = 0; tick < seconds * 10; tick++)); do
        kill -0 "$pid" 2>/dev/null || return 0
        sleep 0.1
    done
    say "$name did not stop within $seconds s: killing it"
    kill -s KILL "$pid" 2>/dev/null || true
}

# The reverse of the start; PostgreSQL last, once nothing is connected. The api drains for up to 27 s.
stop_all() {
    stop "$console_pid" 10 TERM "the console"
    stop "$api_pid" 30 TERM "the api"
    stop "$pg_pid" 60 INT PostgreSQL
}

stopping=
trap 'stopping=1' TERM INT
# A step runs to its end, so a stop never cuts a migration in half; the stop follows it.
check_stop() {
    if [[ -n $stopping ]]; then
        stop_all
        exit 0
    fi
}

supervise() {
    local exited status name
    while true; do
        # A stop that came while the services were starting.
        check_stop
        local -a pids=("$api_pid" "$console_pid")
        [[ -n $pg_pid ]] && pids+=("$pg_pid")
        exited=
        status=0
        wait -n -p exited "${pids[@]}" || status=$?
        check_stop
        [[ -n $exited ]] || continue
        if [[ $exited == "$api_pid" && $status == 75 ]]; then
            say "the api exited 75 to compose a network it left out at start: starting it again"
            start_api
            continue
        fi
        case $exited in
        "$api_pid") name="the api" api_pid= ;;
        "$console_pid") name="the console" console_pid= ;;
        *) name=PostgreSQL pg_pid= ;;
        esac
        say "$name exited with code $status: stopping the rest"
        stop_all
        exit "$status"
    done
}

all() {
    claim_volume
    mode=${MODE:-testnet}
    if embedded; then
        start_database
        check_stop
        bootstrap_roles
    else
        unset_setting FIATLESS_MIGRATION_DATABASE_URL && refuse "DATABASE_URL names your own database: set" \
            "FIATLESS_MIGRATION_DATABASE_URL too, fiatless_schema_owner's URL, so this start migrates it"
        unset_setting DATABASE_DSN && [[ -z ${DATABASE_HOST:-} ]] && refuse "DATABASE_URL names your own database:" \
            "set the api's connection too, DATABASE_DSN or DATABASE_HOST and the rest, as fiatless_runtime"
    fi
    check_stop
    migrate
    check_stop
    # Before the api starts: its key set holds the console's key.
    unset_setting WEBHOOK_SIGNING_KEY && secret webhook-signing-key base64url >/dev/null
    unset_setting FIATLESS_API_KEY && secret console-api-key hex >/dev/null
    start_api
    start_console
    supervise
}

# A command beside a stopped install's database, which runs for it alone. A stop reaches the command first.
run_command() {
    if [[ -s $pgdata/PG_VERSION ]] && embedded && unset_setting DATABASE_DSN && [[ -z ${DATABASE_HOST:-} ]] && mounted; then
        claim_volume
        start_database
        local status pid
        setsid /usr/local/bin/fiatless "$@" &
        pid=$!
        while true; do
            status=0
            wait "$pid" || status=$?
            kill -0 "$pid" 2>/dev/null || break
            kill -s TERM "$pid" 2>/dev/null || true
        done
        stop "$pg_pid" 60 INT PostgreSQL
        exit "$status"
    fi
    exec /usr/local/bin/fiatless "$@"
}

# The health check reads the part from PID 1's command line, so api and console stay the word after fiatless-start.
case ${1:-} in
'') all ;;
api) exec /app/fiatless ;;
console) exec /usr/local/bin/admin-start ;;
*) run_command "$@" ;;
esac
