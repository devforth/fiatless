#!/bin/bash
# prove-reversible.sh <migrations-dir>
#
# G0 step 6: prove fresh up, full down, fresh up again, and down-one/up-one using
# the same pinned golang-migrate CLI contract production uses.
#
# The database is a throwaway container with no named volume, so this touches
# nothing that persists.
#
# Each phase asserts the OUTCOME rather than the exit code alone: a full down that
# left tables behind, or a re-up that produced a different schema, both exit zero.
set -euo pipefail

MIGRATIONS=$(readlink -f "$1")
REPO=$(cd "$(dirname "$0")/../.." && pwd)
# Per run: a fixed name let a second run's cleanup remove the first run's database.
NAME=fiatless-g0-reversible-$$
PGPASS=g0refpassword
MIGRATE_IMAGE=migrate/migrate:v4.19.1
POSTGRES_IMAGE=postgres:18.7-alpine3.24@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71
DSN="postgres://fiatless_schema_owner:$PGPASS@127.0.0.1:5432/fiatless?sslmode=disable"

# -v: the image's anonymous data volume would outlive the container.
cleanup() { docker rm -fv "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

migrate() { docker run --rm --network "container:$NAME" -v "$MIGRATIONS:/migrations:ro" \
  "$MIGRATE_IMAGE" -path=/migrations -database="$DSN" "$@"; }
sql() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  psql -X -U fiatless_schema_owner -d fiatless -Atc "$1"; }
dump() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  pg_dump -U fiatless_schema_owner -d fiatless --schema-only \
  | sed -E 's/^\\(restrict|unrestrict) .*/\\\1 NORMALISED/'; }

echo "starting $POSTGRES_IMAGE (ephemeral)"
docker run -d --name "$NAME" -e POSTGRES_USER=bootstrap \
  -e POSTGRES_PASSWORD="$PGPASS" -e POSTGRES_DB=postgres "$POSTGRES_IMAGE" >/dev/null
# Over TCP: the image's init server answers on the socket alone, then shuts down under the bootstrap's session.
ready() { docker exec "$NAME" pg_isready -h 127.0.0.1 -U bootstrap -d postgres >/dev/null 2>&1; }
for _ in $(seq 1 60); do ready && break; sleep 1; done
ready || { echo "FAIL: $POSTGRES_IMAGE is not ready over TCP after 60 s; its log:"; docker logs --tail 20 "$NAME"; exit 1; }
docker cp "$REPO/application/deploy/bootstrap-db-roles.sh" "$NAME:/tmp/bootstrap.sh" >/dev/null
docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
  -e FIATLESS_SCHEMA_OWNER_PASSWORD="$PGPASS" -e FIATLESS_RUNTIME_PASSWORD="$PGPASS" \
  -e FIATLESS_ADMIN_PASSWORD="$PGPASS" -e POSTGRES_DB=fiatless \
  -e PGUSER=bootstrap -e PGPASSWORD="$PGPASS" "$NAME" sh /tmp/bootstrap.sh >/dev/null

tables() { sql "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relname <> 'schema_migrations'"; }
functions() { sql "SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'"; }

echo "── phase 1: fresh up"
migrate up >/dev/null
FIRST=$(dump)
echo "   version=$(sql "SELECT version||' dirty='||dirty FROM schema_migrations") tables=$(tables) functions=$(functions)"
[ "$(tables)" -gt 0 ] || { echo "FAIL: fresh up created no tables"; exit 1; }

echo "── phase 2: full down"
migrate down -all >/dev/null
LEFT_TABLES=$(tables); LEFT_FUNCS=$(functions)
echo "   tables=$LEFT_TABLES functions=$LEFT_FUNCS"
if [ "$LEFT_TABLES" != "0" ] || [ "$LEFT_FUNCS" != "0" ]; then
  echo "FAIL: full down left $LEFT_TABLES tables and $LEFT_FUNCS functions behind."
  echo "      A down that exits zero while leaving objects is the failure this checks."
  sql "SELECT string_agg(c.relname, ', ') FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relname <> 'schema_migrations'"
  exit 1
fi

echo "── phase 3: fresh up again, and compare to phase 1"
migrate up >/dev/null
SECOND=$(dump)
if [ "$FIRST" != "$SECOND" ]; then
  echo "FAIL: the second fresh up produced a different schema"
  diff <(printf '%s' "$FIRST") <(printf '%s' "$SECOND") | head -20
  exit 1
fi
echo "   identical to phase 1"

echo "── phase 4: down one, up one, and compare again"
migrate down 1 >/dev/null
echo "   after down 1: version=$(sql "SELECT version||' dirty='||dirty FROM schema_migrations") tables=$(tables)"
migrate up 1 >/dev/null
THIRD=$(dump)
if [ "$FIRST" != "$THIRD" ]; then
  echo "FAIL: down-one/up-one did not restore the schema"
  diff <(printf '%s' "$FIRST") <(printf '%s' "$THIRD") | head -20
  exit 1
fi
echo "   identical to phase 1"

echo
echo "ALL PHASES PASSED for $MIGRATIONS"
