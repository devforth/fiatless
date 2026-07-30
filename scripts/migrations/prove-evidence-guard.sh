#!/bin/bash
# prove-evidence-guard.sh <migrations-dir>
#
# G0 step 9: prove the v8 evidence guard is NOT vacuous.
#
# The audited stream carried 64 "cannot downgrade while X evidence exists" refusals
# spread across its down migrations. Squashing rewrites every down as a generated
# drop, so all 64 disappear. One guard on version 8's down replaces them, because
# golang-migrate runs downs in descending order and v8 is the first down of any
# rollback.
#
# A guard that never fires is decoration. This asserts all four outcomes:
#
#   1. fresh install (seeded project only)   -> down 1 SUCCEEDS
#   2. an operator's own project row         -> down 1 REFUSED, witness=projects
#   3. a row in some other table             -> down 1 REFUSED, witness=that table
#   4. remove the rows again                 -> down 1 SUCCEEDS
#
# 1 and 4 are what stop this from being a guard that simply blocks everything;
# 2 and 3 are what stop it from being one that blocks nothing. 2 and 3 exercise
# DIFFERENT branches: projects goes through the seeded-row exclusion, everything
# else through the generic arm.
set -euo pipefail

MIGRATIONS=$(readlink -f "$1")
REPO=$(cd "$(dirname "$0")/../.." && pwd)
NAME=fiatless-g0-evidence
PGPASS=g0evidencepassword
MIGRATE_IMAGE=migrate/migrate:v4.18.3
DSN="postgres://fiatless_schema_owner:$PGPASS@127.0.0.1:5432/fiatless?sslmode=disable"

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

migrate() { docker run --rm --network "container:$NAME" -v "$MIGRATIONS:/migrations:ro" \
  "$MIGRATE_IMAGE" -path=/migrations -database="$DSN" "$@"; }
sql() { docker exec -e PGPASSWORD="$PGPASS" "$NAME" \
  psql -X -U fiatless_schema_owner -d fiatless -Atc "$1"; }

echo "starting postgres:18-alpine (ephemeral)"
docker run -d --name "$NAME" -e POSTGRES_USER=bootstrap \
  -e POSTGRES_PASSWORD="$PGPASS" -e POSTGRES_DB=postgres postgres:18-alpine >/dev/null
for _ in $(seq 1 60); do
  docker exec "$NAME" pg_isready -U bootstrap -d postgres >/dev/null 2>&1 && break; sleep 1
done
docker cp "$REPO/application/deploy/bootstrap-db-roles.sh" "$NAME:/tmp/bootstrap.sh" >/dev/null
docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true \
  -e FIATLESS_SCHEMA_OWNER_PASSWORD="$PGPASS" -e FIATLESS_RUNTIME_PASSWORD="$PGPASS" \
  -e FIATLESS_ADMIN_PASSWORD="$PGPASS" -e POSTGRES_DB=fiatless \
  -e PGUSER=bootstrap -e PGPASSWORD="$PGPASS" "$NAME" sh /tmp/bootstrap.sh >/dev/null

version() { sql "SELECT version FROM schema_migrations"; }
dirty()   { sql "SELECT dirty FROM schema_migrations"; }
functions() { sql "SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='public'"; }

fail() { echo "FAIL: $*"; exit 1; }

# down_must_refuse <expected-witness>
#
# What the refusal must leave behind is the SCHEMA, not the version row. Each
# migration file is one BEGIN/COMMIT, so the guard's exception aborts the whole
# transaction and nothing is dropped -- that is the property worth asserting.
#
# The version row is NOT restored, and that is golang-migrate's own behaviour
# rather than anything this guard does: it stamps the target version with
# dirty=true BEFORE running the file, and only clears dirty on success. So a
# refused rollback reads as "version 7, dirty" while the schema is still fully at
# version 8. Every one of the 64 audited refusals behaved the same way.
down_must_refuse() {
  local want=$1 out before
  before=$(functions)
  if out=$(migrate down 1 2>&1); then
    fail "down 1 succeeded while $want held rows. The guard did not fire."
  fi
  grep -q "refusing to roll back the v1 baseline" <<<"$out" \
    || fail "down 1 failed for the WRONG reason (not the evidence guard):
$out"
  grep -q "public.$want still holds rows" <<<"$out" \
    || fail "the guard fired but named the wrong witness (wanted $want):
$out"
  [ "$(functions)" = "$before" ] \
    || fail "the refusal still destroyed schema: functions went $before -> $(functions).
      The guard must abort before any DROP runs."
  [ "$(dirty)" = "t" ] \
    || fail "a refused rollback should leave the migration marked dirty, got dirty=$(dirty)"
  echo "   refused, witness=$want, all $before functions intact, marked dirty"

  # Recover the version row so the proof can continue. This is not a `migrate
  # force` past a real problem: the transaction demonstrably rolled back, so the
  # schema IS at version 8 and the row is simply stale.
  sql "UPDATE schema_migrations SET version = 8, dirty = false" >/dev/null
}

echo "── setup: fresh up"
migrate up >/dev/null
[ "$(version)" = "8" ] || fail "fresh up did not reach version 8"
echo "   version=$(version), projects=$(sql 'SELECT count(*) FROM projects')"

echo "── case 1: fresh install (only the seeded project) — down must SUCCEED"
migrate down 1 >/dev/null 2>&1 || fail "the guard blocked a rollback of an empty install"
[ "$(version)" = "7" ] || fail "down 1 did not land on version 7 (got $(version))"
migrate up 1 >/dev/null
echo "   succeeded, and restored to version $(version)"

echo "── case 2: an operator's own project row — down must REFUSE"
sql "INSERT INTO projects (id, slug, name, status)
     VALUES ('11111111-1111-1111-1111-111111111111','operator','Operator project','active')" >/dev/null
down_must_refuse projects

echo "── case 3: a row in a table other than projects — down must REFUSE naming it"
sql "DELETE FROM projects WHERE slug = 'operator'" >/dev/null
# coins: four plain columns and no foreign keys, so one row needs no fixture. Any
# non-projects table exercises the same branch; this one just needs the least setup.
VICTIM=coins
sql "SELECT to_regclass('public.$VICTIM')" | grep -q . \
  || fail "$VICTIM no longer exists; pick another FK-free table for the generic arm"
sql "INSERT INTO $VICTIM (id, code, name, symbol)
     VALUES ('22222222-2222-2222-2222-222222222222','GUARDPROBE','Guard probe','GP')" >/dev/null
[ "$(sql "SELECT count(*) FROM $VICTIM")" = "1" ] \
  || fail "the $VICTIM probe row was not inserted, so the refusal below would prove nothing"
echo "   inserted one $VICTIM row"
down_must_refuse "$VICTIM"

echo "── case 4: remove it again — down must SUCCEED"
sql "DELETE FROM $VICTIM" >/dev/null
migrate down 1 >/dev/null 2>&1 || fail "the guard still blocked after the evidence was removed"
[ "$(version)" = "7" ] || fail "down 1 did not land on version 7 (got $(version))"
echo "   succeeded, version=$(version)"

echo
echo "EVIDENCE GUARD PROVEN NON-VACUOUS for $MIGRATIONS"
echo "  empty install rolls back; a row in projects or $VICTIM refuses; removing it re-permits."
