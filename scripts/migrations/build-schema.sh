#!/bin/bash
# build-schema.sh <migrations-dir> <output-dump> <tag>
#
# G0's equivalence oracle: builds a schema from one migration directory so two
# directories can be diffed.
#
# Builds one throwaway PostgreSQL 18 database from a migration directory using
# production's own role bootstrap and the pinned golang-migrate CLI, then dumps
# its schema WITH owners and privileges.
#
# Throwaway on purpose: no named volume is used, so nothing touches the local
# Fiatless volumes while the non-local-database gate is still open.
set -euo pipefail

MIGRATIONS=$(readlink -f "$1")
OUT=$2
TAG=$3
NAME="fiatless-g0-$TAG"
REPO=$(cd "$(dirname "$0")/../.." && pwd)
PGPASS=g0refpassword
MIGRATE_IMAGE=migrate/migrate:v4.18.3

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

echo "[$TAG] starting postgres:18-alpine (ephemeral, no volume)"
docker run -d --name "$NAME" \
  -e POSTGRES_USER=bootstrap \
  -e POSTGRES_PASSWORD="$PGPASS" \
  -e POSTGRES_DB=postgres \
  postgres:18-alpine >/dev/null

for _ in $(seq 1 60); do
  if docker exec "$NAME" pg_isready -U bootstrap -d postgres >/dev/null 2>&1; then break; fi
  sleep 1
done
docker exec "$NAME" pg_isready -U bootstrap -d postgres >/dev/null

echo "[$TAG] bootstrapping production's four roles and the database"
docker cp "$REPO/application/deploy/bootstrap-db-roles.sh" "$NAME:/tmp/bootstrap.sh" >/dev/null
docker exec \
  -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
  -e FIATLESS_SCHEMA_OWNER_PASSWORD="$PGPASS" \
  -e FIATLESS_RUNTIME_PASSWORD="$PGPASS" \
  -e FIATLESS_ADMIN_PASSWORD="$PGPASS" \
  -e POSTGRES_DB=fiatless \
  -e PGUSER=bootstrap \
  -e PGPASSWORD="$PGPASS" \
  "$NAME" sh /tmp/bootstrap.sh

echo "[$TAG] applying migrations with $MIGRATE_IMAGE (production's CLI contract)"
DSN="postgres://fiatless_schema_owner:$PGPASS@127.0.0.1:5432/fiatless?sslmode=disable"
docker run --rm --network "container:$NAME" \
  -v "$MIGRATIONS:/migrations:ro" \
  "$MIGRATE_IMAGE" -path=/migrations -database="$DSN" up

echo "[$TAG] recording the applied version"
docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  psql -X -U fiatless_schema_owner -d fiatless -Atc \
  "SELECT version || ' dirty=' || dirty FROM schema_migrations"

echo "[$TAG] dumping the schema with owners and privileges"
# pg_dump 18 wraps its output in \restrict/\unrestrict with a RANDOM token per
# run, as a psql-injection guard. Two dumps of the identical schema therefore
# differ on exactly those two lines, which would read as a schema difference in
# the equivalence comparison. Normalising the token is safe -- it carries no
# schema information -- and normalising it HERE rather than in the comparison
# keeps the artefact itself reproducible.
docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  pg_dump -U fiatless_schema_owner -d fiatless \
  --schema-only \
  | sed -E 's/^\\(restrict|unrestrict) .*/\\\1 NORMALISED/' \
  > "$OUT"

echo "[$TAG] wrote $OUT ($(wc -l < "$OUT") lines)"
