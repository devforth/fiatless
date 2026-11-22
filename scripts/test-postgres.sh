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
# databases until stop. Without the variable, suites start their own containers, as CI does.
set -euo pipefail

NAME=fiatless-test-postgres
PORT=55432
failed=

running() { [[ $(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null) == true ]]; }

case ${1:-} in
start)
    if ! running; then
        # A stopped leftover only: a running server is never removed here.
        docker rm -v "$NAME" >/dev/null 2>&1 || true
        # The harness's settings, with connections for several suites at -p 4. A concurrent start may win the
        # name; readiness below decides.
        failed=$(docker run -d --rm --name "$NAME" -p "127.0.0.1:$PORT:5432" --shm-size=1g \
            --tmpfs /var/lib/postgresql:rw \
            -e POSTGRES_USER=fiatless -e POSTGRES_PASSWORD=fiatless -e POSTGRES_DB=fiatless \
            postgres:18.7-alpine3.24@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71 \
            -c full_page_writes=off -c max_wal_size=64MB -c max_connections=1000 2>&1 >/dev/null) || true
    fi
    for _ in $(seq 120); do
        # Over TCP: the image's init server listens on the socket alone.
        docker exec "$NAME" pg_isready -q -h 127.0.0.1 -U fiatless -d fiatless 2>/dev/null && exit 0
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
