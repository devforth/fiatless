#!/bin/bash
#
# fiatless-start, the image's entrypoint (under tini, which reaps for it):
#
#   (nothing)      everything in this container: PostgreSQL 19 on the volume at /var/lib/fiatless, its roles,
#                  fiatless migrate, the api and the console, started in that order and stopped in reverse, PostgreSQL
#                  last. DATABASE_URL set means your own database: no PostgreSQL starts here. A setting you leave unset
#                  that an install needs (the database roles' passwords, WEBHOOK_SIGNING_KEY, ADMINFORTH_SECRET, the
#                  console's key) is generated once on the volume and never printed. A console that exits starts again
#                  in place, after a wait that doubles from 1 s to a minute, while the api and PostgreSQL keep running.
#                  An api that exits 75, to compose a network it left out at start, starts again; any other exit of the
#                  api or PostgreSQL stops the rest and ends the container.
#                  Start it with --user 0: PostgreSQL runs as postgres, the api as fiatless and the console as
#                  fiatless-console, and only this script keeps root, to start and stop them.
#   api | console  that one service in a container of its own, as fiatless; the production composition runs the
#                  console so, and the api as /app/fiatless itself, PID 1
#   reset-database-password
#                  a new password for the embedded database's superuser, on a stopped install's volume that lost
#                  secrets/postgres-password: the cluster keeps the password it was made with, so no start makes a new one
#   <command>      a fiatless command (fiatless help), as fiatless; on a stopped install's volume its database runs for
#                  the command
#
# Why the parts run as different users: the api holds your seeds in its environment, and the console is a web
# application. A process can read the environment and the memory of any other process of its own user, so a console
# that shared the api's user would hand every seed to whoever broke into it. Here the console runs as a user of its own,
# the api shuts out even its own user (it is not dumpable: it leaves no core dump, and a debugger needs root's ptrace
# capability to attach to it), and each secret generated on the volume belongs to the one user that reads it. This
# script keeps root and every setting you pass, and whoever runs Docker on the host reaches all of it: real money runs
# the production composition, each part in a container of its own with an external PostgreSQL, or this image on a host
# nobody else uses.
#
# Neither part checks the Host header, and neither needs to. The api reads none; the console reads it only to name its
# own websocket in its CSP (securityHeaders.ts), so a page opens a websocket only to the name it was loaded from. Every
# api route but /livez, /readyz and the icons under /static takes a key this install generated or its operator made, and
# the console's session cookie goes only to the name the browser signed in at, so a page that rebinds its own name to
# this host can call nothing.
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

# only <NAME=value>... -- <command...>: execs the command, in a subshell or the background, with those settings alone in
# its environment, not on env -i's command line, which every process reads; env -u drops what bash cannot unset too.
only() {
    local entry
    local -A kept=()
    local -a drop=()
    while [[ $1 != -- ]]; do
        kept[${1%%=*}]=1
        export "$1"
        shift
    done
    shift
    while IFS= read -r -d '' entry; do
        [[ -n ${kept[${entry%%=*}]:-} ]] || drop+=(-u "${entry%%=*}")
    done < <(env -0)
    exec env "${drop[@]}" "$@"
}

# own <file> <user>: that user's alone, to read.
own() {
    chmod 0400 "$1"
    chown "$2:$2" "$1"
}

# secret <name> <generator> <reader>: the path of a value generated once on the volume, which only its reader reads;
# its name is logged, never its value.
secret() {
    local file=$secrets/$1
    if [[ ! -s $file ]]; then
        "$2" >"$file.new"
        mv "$file.new" "$file"
        say "generated ${1//-/ } on the volume"
    fi
    own "$file" "$3"
    printf '%s' "$file"
}

# Root, which alone can start each part as its own user, with the capabilities that takes: chown, read and hand over
# each part's files, and signal and switch to its user.
need_root() {
    ((EUID == 0)) || refuse "this image runs PostgreSQL, the api and the console each as a user of its own, which" \
        "only root can arrange: start it with --user 0 (none of them runs as root), or run each part in a container" \
        "of its own as the production composition does"
    local held
    held=$(awk '/^CapEff:/ { print $2 }' /proc/self/status)
    # CHOWN, DAC_OVERRIDE, FOWNER, KILL, SETGID and SETUID.
    (((16#$held & 0xeb) == 0xeb)) || refuse "starting each part as its own user needs the capabilities CHOWN," \
        "DAC_OVERRIDE, FOWNER, KILL, SETGID and SETUID, which docker run gives by default: add back those you dropped"
}

mounted() { awk -v dir="$data" '$5 == dir { found = 1 } END { exit !found }' /proc/self/mountinfo; }

# One container per volume: two PostgreSQL servers on one data directory corrupt it, and neither can see the other's
# lock from another container. Children inherit descriptor 9, so the claim lasts until the last of them exits.
claim_volume() {
    mounted || refuse "nothing is mounted at $data, so the database and the secrets generated for it would go with this" \
        "container: run it with -v fiatless-data:$data"
    [[ -w $data ]] || refuse "$data is mounted read-only: the database and its secrets need it writable"
    # Only root writes here, so root follows no link another user left: a volume that is not root's must be empty.
    [[ $(stat -c %u "$data") == 0 || -z $(ls -A "$data") ]] || refuse "$data holds files of uid" \
        "$(stat -c %u "$data"), as an image that ran every part as one user left them: hand them to root first, from the" \
        "host (chown -R 0:0 <volume>, then chown -R 70:70 <volume>/postgres), or start on a new volume"
    exec 9>"$data/.lock"
    flock -n 9 || refuse "another container is running on this volume: stop it first, or run a command in it with" \
        "docker exec <container> fiatless <command>"
    # Root's, and only to pass through: each part opens its own files by name and lists nothing.
    mkdir -p "$secrets"
    chown root:root "$data" "$secrets"
    chmod 0711 "$data" "$secrets"
}

embedded() { unset_setting DATABASE_URL; }

# The api's whole connection, its role's password in it, in a file only the api reads. Written at every start: the
# password file is the one to change.
write_runtime_dsn() {
    local password
    password=$(<"$(secret runtime-password hex root)")
    printf 'host=%s dbname=fiatless user=fiatless_runtime password=%s' "$run" "$password" >"$secrets/runtime-dsn.new"
    own "$secrets/runtime-dsn.new" fiatless
    mv "$secrets/runtime-dsn.new" "$secrets/runtime-dsn"
}

pg_pid=
start_database() {
    local password version
    # The cluster keeps the password it was made with: a new one would lock every start out of it.
    [[ -s $secrets/postgres-password || ! -s $pgdata/PG_VERSION ]] || refuse "the volume's database was made with" \
        "the password in $secrets/postgres-password, which is gone, and a new one would not open it. Put the file back" \
        "from a backup of the volume, or set a new password with this container stopped:" \
        "docker run --rm --user 0 -v <volume>:$data <image> reset-database-password"
    password=$(secret postgres-password hex postgres)
    write_runtime_dsn
    chown postgres:postgres "$run"
    chmod 0711 "$run"
    if [[ ! -s $pgdata/PG_VERSION ]]; then
        say "creating the database cluster"
        rm -rf "$pgdata.new"
        # Into a new directory first: a start cut off part way leaves no cluster that cannot start.
        install -d -o postgres -g postgres -m 0700 "$pgdata.new"
        env -i PATH="$PATH" LANG="$LANG" ${TZ:+TZ="$TZ"} su-exec postgres initdb --pgdata="$pgdata.new" \
            --username=postgres --pwfile="$password" --encoding=UTF8 --auth-local=scram-sha-256 --auth-host=reject \
            >/dev/null
        mv "$pgdata.new" "$pgdata"
    fi
    # As postgres, whose directory it is. The environment is cleared before the user changes, here and below: a host
    # process of uid 70 reads whatever a process of that uid holds.
    version=$(env -i PATH="$PATH" su-exec postgres cat "$pgdata/PG_VERSION")
    [[ $version == "$major" ]] || refuse "the volume holds a PostgreSQL $version database and this image runs $major:" \
        "upgrade it (pg_dump from the old image, pg_restore into this one) before starting"
    # The volume's claim shows no server runs on it, so a pid file is what a killed container left.
    rm -f "$pgdata/postmaster.pid"
    # The socket alone, which never leaves the container: no TCP listener, so no TLS to configure. Every part connects
    # to it, each with its own role's password.
    setsid env -i PATH="$PATH" LANG="$LANG" su-exec postgres postgres -D "$pgdata" -c listen_addresses= \
        -c unix_socket_directories="$run" -c unix_socket_permissions=0777 -c jit=off &
    pg_pid=$!
    # Recovery after an unclean stop replays the WAL first: a short bound would cut it at every restart.
    for _ in $(seq 3600); do
        pg_isready -q -h "$run" -U postgres -d postgres && return 0
        kill -0 "$pg_pid" 2>/dev/null || refuse "PostgreSQL stopped while starting: the lines above say why"
        sleep 0.25
    done
    refuse "PostgreSQL did not accept connections within 15 minutes"
}

# Its roles and database, each run: the role passwords are the volume's, and this script reads each and passes it on.
bootstrap_roles() {
    (only PATH="$PATH" PGHOST="$run" PGUSER=postgres PGDATABASE=postgres POSTGRES_DB=fiatless \
        PGPASSWORD="$(<"$(secret postgres-password hex postgres)")" FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
        FIATLESS_SCHEMA_OWNER_PASSWORD="$(<"$(secret schema-owner-password hex root)")" \
        FIATLESS_RUNTIME_PASSWORD="$(<"$(secret runtime-password hex root)")" \
        FIATLESS_ADMIN_PASSWORD="$(<"$(secret admin-password hex root)")" \
        -- setsid su-exec postgres sh /usr/local/lib/fiatless/bootstrap-db-roles.sh) >/dev/null
}

migrate() {
    if embedded; then
        (only PATH="$PATH" PGPASSWORD="$(<"$(secret schema-owner-password hex root)")" -- setsid su-exec fiatless \
            /app/fiatless migrate -database "host=$run dbname=fiatless user=fiatless_schema_owner" up)
    else
        (only PATH="$PATH" FIATLESS_MIGRATION_DATABASE_URL="$(setting FIATLESS_MIGRATION_DATABASE_URL)" -- \
            setsid su-exec fiatless /app/fiatless migrate up)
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
    local -a settings=(PATH="$PATH" NODE_ENV=production MODE="$mode" FIATLESS_BASE_URL="http://127.0.0.1:${PORT:-8080}"
        FIATLESS_VERSION="${FIATLESS_VERSION:-}")
    local name password
    for name in $(compgen -e); do
        case $name in
        ADMINFORTH_* | CONSOLE_* | ANTHROPIC_API_KEY | ANTHROPIC_API_KEY_FILE | OPENAI_API_KEY | OPENAI_API_KEY_FILE | \
            FIATLESS_API_KEY | FIATLESS_API_KEY_FILE | TZ | HTTP_PROXY | HTTPS_PROXY | NO_PROXY | http_proxy | \
            https_proxy | no_proxy) settings+=("$name=${!name}") ;;
        esac
    done
    if embedded; then
        password=$(<"$(secret admin-password hex root)")
        settings+=("DATABASE_URL=postgres://fiatless_admin:$password@localhost/fiatless?host=$run")
    else
        [[ -n ${DATABASE_URL:-} ]] && settings+=("DATABASE_URL=$DATABASE_URL")
        [[ -n ${DATABASE_URL_FILE:-} ]] && settings+=("DATABASE_URL_FILE=$DATABASE_URL_FILE")
    fi
    unset_setting ADMINFORTH_SECRET &&
        settings+=("ADMINFORTH_SECRET_FILE=$(secret adminforth-secret hex fiatless-console)")
    unset_setting FIATLESS_API_KEY && settings+=("FIATLESS_API_KEY_FILE=$(secret console-api-key hex fiatless-console)")
    # The SPA's working copy, which the console writes at start; the directory alone, so root follows nothing in it.
    chown fiatless-console:fiatless-console /code/.adminforth
    only "${settings[@]}" -- setsid su-exec fiatless-console /usr/local/bin/admin-start &
    console_pid=$!
    console_started=$SECONDS
}

# A console's exit never stops the payments: it starts again after 1 s, doubling to a minute; ten minutes up resets it.
console_wait= console_backoff=1 console_started=0
restart_console() {
    ((SECONDS - console_started < 600)) || console_backoff=1
    say "the console exited with code $1: starting it again in $console_backoff s; the api and PostgreSQL keep running"
    sleep "$console_backoff" &
    console_wait=$!
    console_backoff=$((console_backoff < 30 ? console_backoff * 2 : 60))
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
        local -a pids=("$api_pid")
        [[ -n $console_pid ]] && pids+=("$console_pid")
        [[ -n $console_wait ]] && pids+=("$console_wait")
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
        "$console_pid")
            console_pid=
            restart_console "$status"
            continue
            ;;
        "$console_wait")
            console_wait=
            start_console
            continue
            ;;
        "$api_pid") name="the api" api_pid= ;;
        *) name=PostgreSQL pg_pid= ;;
        esac
        say "$name exited with code $status: stopping the rest"
        stop_all
        exit "$status"
    done
}

all() {
    need_root
    claim_volume
    mode=${MODE:-testnet}
    if embedded; then
        start_database
        check_stop
        bootstrap_roles
    else
        unset_setting FIATLESS_MIGRATION_DATABASE_URL && refuse "DATABASE_URL names your own database: set" \
            "FIATLESS_MIGRATION_DATABASE_URL too, fiatless_schema_owner's URL, so this start migrates it"
        unset_setting DATABASE_DSN && refuse "DATABASE_URL names your own database: set DATABASE_DSN too, the api's" \
            "connection as fiatless_runtime"
    fi
    check_stop
    migrate
    check_stop
    # Before the api starts: its key set holds the console's key, by the digest the api keeps of its own.
    unset_setting WEBHOOK_SIGNING_KEY && secret webhook-signing-key base64url fiatless >/dev/null
    if unset_setting FIATLESS_API_KEY; then
        tr -d '\n' <"$(secret console-api-key hex fiatless-console)" | sha256sum | cut -d' ' -f1 \
            >"$secrets/console-api-key.sha256.new"
        mv "$secrets/console-api-key.sha256.new" "$secrets/console-api-key.sha256"
        own "$secrets/console-api-key.sha256" fiatless
    fi
    start_api
    start_console
    supervise
}

# A command beside a stopped install's database, which runs for it alone. A stop reaches the command first.
run_command() {
    if [[ -e $pgdata ]] && embedded && unset_setting DATABASE_DSN && mounted; then
        need_root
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

# A new password for the database's superuser, set with no server running, and its file replaced only once it is set; an
# error names no statement, so no password.
reset_database_password() {
    need_root
    claim_volume
    [[ -s $pgdata/PG_VERSION ]] || refuse "this volume holds no database, so there is no password to reset"
    rm -f "$pgdata/postmaster.pid"
    hex >"$secrets/postgres-password.new"
    printf "ALTER ROLE postgres PASSWORD '%s';\n" "$(<"$secrets/postgres-password.new")" |
        env -i PATH="$PATH" LANG="$LANG" su-exec postgres postgres --single -D "$pgdata" \
            -c log_min_error_statement=panic postgres >/dev/null
    mv "$secrets/postgres-password.new" "$secrets/postgres-password"
    own "$secrets/postgres-password" postgres
    say "set a new password for the database's superuser: start the container again"
}

# A part on its own runs as fiatless, started as root too.
as_fiatless() {
    ((EUID != 0)) || exec su-exec fiatless "$@"
    exec "$@"
}

# The health check reads the part from PID 1's command line, so api and console stay the word after fiatless-start.
case ${1:-} in
'') all ;;
api) as_fiatless /app/fiatless ;;
console) as_fiatless /usr/local/bin/admin-start ;;
reset-database-password) reset_database_password ;;
*) run_command "$@" ;;
esac
