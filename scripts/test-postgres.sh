#!/bin/bash
# test-postgres.sh start|stop|env
#
# One PostgreSQL that local Go suites share instead of a container per test package: each container start or
# stop adds or removes a network interface, and Chrome cancels page loads on each (ERR_NETWORK_CHANGED).
#
#   scripts/test-postgres.sh start            # idempotent; safe from several worktrees at once
#   eval "$(scripts/test-postgres.sh env)"    # then go test as usual
#   scripts/test-postgres.sh stop             # removes the server and every database on it
#
# Every test binary builds its own template and databases there and drops them at its end; a killed run leaves its
# databases until the next start, which drops them. Without the variable, suites start their own containers, as CI does.
set -euo pipefail

NAME=fiatless-test-postgres
PORT=55432
IMAGE=postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54
failed=

running() { [[ $(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null) == true ]]; }

# The databases of test binaries that are gone: each name carries its binary's pid (t_<package>_<pid>_<n>_...).
# A database still in use is never dropped. shortcut: pids are this host's, so a suite run in another pid namespace (a
# container) loses its idle template here; name databases by something else before one shares this server.
prune() {
    local name
    command -v ps >/dev/null || return 0
    docker exec "$NAME" psql -U fiatless -d fiatless -XAtc 'SELECT datname FROM pg_database' | while read -r name; do
        [[ $name =~ ^t_[a-z0-9_]+_([0-9]+)_[0-9]+_([0-9]+|template)$ ]] || continue
        ps -p "${BASH_REMATCH[1]}" >/dev/null 2>&1 && continue
        docker exec "$NAME" psql -U fiatless -d fiatless -Xqc "DROP DATABASE IF EXISTS $name" >/dev/null 2>&1 &&
            echo "dropped $name: the test binary that made it is gone" >&2
    done
}

case ${1:-} in
start)
    if ! running; then
        # A stopped leftover only: a running server is never removed here.
        docker rm -v "$NAME" >/dev/null 2>&1 || true
        # The harness's settings, with connections for several suites at -p 4. Equal limits: it never swaps, which would
        # put its in-memory data on the disk. A concurrent start may win the name; readiness below decides.
        failed=$(docker run -d --rm --name "$NAME" -p "127.0.0.1:$PORT:5432" --shm-size=1g \
            --tmpfs /var/lib/postgresql:rw --memory 24g --memory-swap 24g \
            -e POSTGRES_USER=fiatless -e POSTGRES_PASSWORD=fiatless -e POSTGRES_DB=fiatless \
            "$IMAGE" -c full_page_writes=off -c max_wal_size=64MB -c max_connections=1000 2>&1 >/dev/null) || true
    fi
    for _ in $(seq 120); do
        # Over TCP: the image's init server listens on the socket alone.
        if docker exec "$NAME" pg_isready -q -h 127.0.0.1 -U fiatless -d fiatless 2>/dev/null; then
            # A running server keeps the release it started with, so once the pin moves it is refused, not used.
            image=$(docker inspect -f '{{.Config.Image}}' "$NAME")
            if [[ $image != "$IMAGE" ]]; then
                echo "$NAME runs $image, not $IMAGE: once no suite uses it, run $0 stop, then start" >&2
                exit 1
            fi
            prune || true
            exit 0
        fi
        sleep 0.5
    done
    echo "$NAME is not ready after 60 s${failed:+: $failed}" >&2
    exit 1
    ;;
stop)
    docker rm -fv "$NAME" >/dev/null 2>&1 || true
    ;;
env)
    echo "export FIATLESS_TEST_POSTGRES_DSN='host=127.0.0.1 port=$PORT user=fiatless password=fiatless dbname=fiatless sslmode=disable'"
    ;;
*)
    echo "usage: $0 start|stop|env" >&2
    exit 2
    ;;
esac
