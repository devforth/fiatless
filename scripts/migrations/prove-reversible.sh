#!/bin/bash
# prove-reversible.sh <migrations-dir> [<previous-release-migrations-dir> [<previous-release-fiatless-binary>]]
#
# With the runner production uses (fiatless migrate, built from this tree): prove fresh up, full down,
# fresh up again, and down-one/up-one. Given the previous release's migrations directory, also prove that rolling the
# versioned migrations back to its head and applying its definitions gives exactly a fresh install of it, and that an
# up from there gives this release's schema again. Given the previous release's binary too, that release's steps run
# with it, as a rollback runs its image's; a runner reads only its own release's layout of definitions.
#
# The database is a throwaway container with no named volume, so this touches nothing that persists.
#
# Each phase asserts the OUTCOME rather than the exit code alone: a full down that
# left tables behind, or a re-up that produced a different schema, both exit zero.
set -euo pipefail

MIGRATIONS=$(readlink -f "${1:?usage: prove-reversible.sh <migrations-dir> [<previous-release-migrations-dir> [<previous-release-fiatless-binary>]]}")
PREVIOUS=${2:+$(readlink -f "$2")}
PREVIOUS_BINARY=${3:+$(readlink -f "$3")}
REPO=$(cd "$(dirname "$0")/../.." && pwd)
# Per run: a fixed name let a second run's cleanup remove the first run's database.
NAME=fiatless-g0-reversible-$$
PGPASS=g0refpassword
POSTGRES_IMAGE=postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54
WORK=$(mktemp -d)

# -v: the image's anonymous data volume would outlive the container.
cleanup() { docker rm -fv "$NAME" >/dev/null 2>&1 || true; rm -rf "$WORK"; }
trap cleanup EXIT

echo "building fiatless migrate from $REPO"
(cd "$REPO/application/backend" && go build -o "$WORK/fiatless" ./cmd/fiatless)

# migrate DATABASE DIR WORDS...: the runner on one of the container's databases, with that directory's migrations.
migrate() {
  local database=$1 dir=$2 binary=$WORK/fiatless
  shift 2
  if [ "$dir" = "$PREVIOUS" ] && [ -n "$PREVIOUS_BINARY" ]; then binary=$PREVIOUS_BINARY; fi
  "$binary" migrate \
    -database="postgres://fiatless_schema_owner:$PGPASS@127.0.0.1:$PORT/$database?sslmode=verify-full&sslrootcert=$WORK/ca.pem" \
    -path="$dir" "$@"
}
sql() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  psql -X -U fiatless_schema_owner -d fiatless -Atc "$1"; }
dump() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  pg_dump -U fiatless_schema_owner -d "${1:-fiatless}" --schema-only \
  | sed -E 's/^\\(restrict|unrestrict) .*/\\\1 NORMALISED/'; }
same() {
  if [ "$1" != "$2" ]; then
    echo "FAIL: $3"
    diff <(printf '%s' "$1") <(printf '%s' "$2") | head -20
    exit 1
  fi
}

echo "starting $POSTGRES_IMAGE (ephemeral)"
docker run -d --name "$NAME" -p 127.0.0.1::5432 -e POSTGRES_USER=bootstrap \
  -e POSTGRES_PASSWORD="$PGPASS" -e POSTGRES_DB=postgres "$POSTGRES_IMAGE" >/dev/null
# Over TCP: the image's init server answers on the socket alone, then shuts down under the bootstrap's session.
ready() { docker exec "$NAME" pg_isready -h 127.0.0.1 -U bootstrap -d postgres >/dev/null 2>&1; }
for _ in $(seq 1 60); do ready && break; sleep 1; done
ready || { echo "FAIL: $POSTGRES_IMAGE is not ready over TCP after 60 s; its log:"; docker logs --tail 20 "$NAME"; exit 1; }
PORT=$(docker port "$NAME" 5432/tcp | sed -n '1s/.*://p')
# fiatless migrate takes TLS that checks the server's name, or a socket: a CA of this run's own signs 127.0.0.1.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=prove-reversible CA" \
  -keyout "$WORK/ca.key" -out "$WORK/ca.pem" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=127.0.0.1" -keyout "$WORK/server.key" -out "$WORK/server.csr" 2>/dev/null
openssl x509 -req -in "$WORK/server.csr" -CA "$WORK/ca.pem" -CAkey "$WORK/ca.key" -CAcreateserial -days 1 \
  -extfile <(printf 'subjectAltName=IP:127.0.0.1\n') -out "$WORK/server.crt" 2>/dev/null
docker cp "$WORK/server.crt" "$NAME:/var/lib/postgresql/server.crt" >/dev/null
docker cp "$WORK/server.key" "$NAME:/var/lib/postgresql/server.key" >/dev/null
docker exec "$NAME" sh -c 'chown postgres:postgres /var/lib/postgresql/server.* && chmod 0600 /var/lib/postgresql/server.key'
docker exec -e PGPASSWORD="$PGPASS" "$NAME" psql -X -q -v ON_ERROR_STOP=1 -U bootstrap -d postgres \
  -c "ALTER SYSTEM SET ssl_cert_file = '/var/lib/postgresql/server.crt'" \
  -c "ALTER SYSTEM SET ssl_key_file = '/var/lib/postgresql/server.key'" -c "ALTER SYSTEM SET ssl = on" \
  -c "SELECT pg_reload_conf()" >/dev/null
tls() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" psql -X -At \
  "host=127.0.0.1 user=bootstrap dbname=postgres sslmode=require" -c 'SELECT 1' >/dev/null 2>&1; }
for _ in $(seq 1 30); do tls && break; sleep 1; done
tls || { echo "FAIL: $POSTGRES_IMAGE serves no TLS 30 s after its reload; its log:"; docker logs --tail 20 "$NAME"; exit 1; }
docker cp "$REPO/application/deploy/bootstrap-db-roles.sh" "$NAME:/tmp/bootstrap.sh" >/dev/null
bootstrap() { docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
  -e FIATLESS_SCHEMA_OWNER_PASSWORD="$PGPASS" -e FIATLESS_RUNTIME_PASSWORD="$PGPASS" \
  -e FIATLESS_ADMIN_PASSWORD="$PGPASS" -e POSTGRES_DB="$1" \
  -e PGUSER=bootstrap -e PGPASSWORD="$PGPASS" "$NAME" sh /tmp/bootstrap.sh >/dev/null; }
bootstrap fiatless

# The runner's bookkeeping stays after a full down, as golang-migrate's table does.
tables() { sql "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relname NOT IN ('schema_migrations', 'schema_definitions')"; }
functions() { sql "SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'"; }

echo "── phase 1: fresh up"
migrate fiatless "$MIGRATIONS" up >/dev/null
FIRST=$(dump)
echo "   version=$(sql "SELECT version||' dirty='||dirty FROM schema_migrations") tables=$(tables) functions=$(functions)"
[ "$(tables)" -gt 0 ] || { echo "FAIL: fresh up created no tables"; exit 1; }

echo "── phase 2: full down"
migrate fiatless "$MIGRATIONS" down -all >/dev/null
LEFT_TABLES=$(tables); LEFT_FUNCS=$(functions)
echo "   tables=$LEFT_TABLES functions=$LEFT_FUNCS"
if [ "$LEFT_TABLES" != "0" ] || [ "$LEFT_FUNCS" != "0" ]; then
  echo "FAIL: full down left $LEFT_TABLES tables and $LEFT_FUNCS functions behind."
  echo "      A down that exits zero while leaving objects is the failure this checks."
  sql "SELECT string_agg(c.relname, ', ') FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind='r' AND c.relname NOT IN ('schema_migrations', 'schema_definitions')"
  exit 1
fi

echo "── phase 3: fresh up again, and compare to phase 1"
migrate fiatless "$MIGRATIONS" up >/dev/null
same "$FIRST" "$(dump)" "the second fresh up produced a different schema"
echo "   identical to phase 1"

echo "── phase 4: down one, up one, and compare again"
migrate fiatless "$MIGRATIONS" down 1 >/dev/null
echo "   after down 1: version=$(sql "SELECT version||' dirty='||dirty FROM schema_migrations") tables=$(tables)"
migrate fiatless "$MIGRATIONS" up >/dev/null
same "$FIRST" "$(dump)" "down-one/up-one did not restore the schema"
echo "   identical to phase 1"

if [ -n "$PREVIOUS" ]; then
  echo "── phase 5: back to the previous release, its definitions applied again, and forward"
  bootstrap fiatless_previous
  migrate fiatless_previous "$PREVIOUS" up >/dev/null
  PREVIOUS_FRESH=$(dump fiatless_previous)
  versions() { find "$1" -maxdepth 1 -name '*.up.sql' -printf '%f\n' | sed -n 's/^\([0-9]*\)_.*/\1/p' | sort -n; }
  HEAD=$(versions "$PREVIOUS" | tail -n 1)
  NEWER=$(versions "$MIGRATIONS" | awk -v head="${HEAD:-0}" '$1 > head' | wc -l)
  echo "   the previous release ends at version ${HEAD:-none}; this one adds $NEWER"
  [ "$NEWER" -eq 0 ] || migrate fiatless "$MIGRATIONS" down "$NEWER" >/dev/null
  migrate fiatless "$PREVIOUS" up >/dev/null
  same "$PREVIOUS_FRESH" "$(dump)" "rolled back with the previous release's definitions, the schema is not a fresh install of it"
  echo "   identical to a fresh install of the previous release"
  migrate fiatless "$MIGRATIONS" up >/dev/null
  same "$FIRST" "$(dump)" "an up from the previous release did not give this release's schema"
  echo "   identical to phase 1"
fi

echo
echo "ALL PHASES PASSED for $MIGRATIONS${PREVIOUS:+ after $PREVIOUS}"
