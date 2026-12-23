#!/bin/sh
set -eu

: "${FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP:?FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP is required}"
if [ "$FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP" != true ]; then
  echo "database role bootstrap is restricted to the local/demo deployment" >&2
  exit 1
fi

: "${FIATLESS_SCHEMA_OWNER_PASSWORD:?FIATLESS_SCHEMA_OWNER_PASSWORD is required}"
: "${FIATLESS_RUNTIME_PASSWORD:?FIATLESS_RUNTIME_PASSWORD is required}"
: "${FIATLESS_ADMIN_PASSWORD:?FIATLESS_ADMIN_PASSWORD is required}"

DB_NAME=${POSTGRES_DB:-fiatless}
BOOTSTRAP_DB_ROLE=${PGUSER:-${POSTGRES_USER:-}}
case "$BOOTSTRAP_DB_ROLE" in
  fiatless_schema_owner|fiatless_runtime|fiatless_admin)
    echo "PostgreSQL bootstrap role must be separate from Fiatless application roles" >&2
    exit 1
    ;;
esac
case "$DB_NAME" in
  ''|*[!A-Za-z0-9_]*)
    echo "POSTGRES_DB must contain only ASCII letters, digits, and underscores" >&2
    exit 1
    ;;
esac

# Compose interpolates these values into PostgreSQL URLs. Fail early rather
# than silently using a malformed URL when a local override needs escaping.
if [ "${FIATLESS_REQUIRE_URI_SAFE_ROLE_PASSWORDS:-false}" = true ]; then
  for role_password in "$FIATLESS_SCHEMA_OWNER_PASSWORD" "$FIATLESS_RUNTIME_PASSWORD" "$FIATLESS_ADMIN_PASSWORD"; do
    case "$role_password" in
      ''|*[!A-Za-z0-9._~-]*)
        echo "local Compose database passwords must use RFC 3986 unreserved characters" >&2
        exit 1
        ;;
    esac
  done
fi

# Local-only: creates the three roles, resets their passwords and creates an
# empty database owned by fiatless_schema_owner. Production roles come from the
# production deploy runbook. Role names are fixed because the baseline verifies
# this exact trust boundary.
# Values supplied through psql variables are SQL-quoted by psql.
psql -X --dbname=postgres --set=ON_ERROR_STOP=1 \
  --set=db_name="$DB_NAME" <<'SQL'
\getenv schema_owner_password FIATLESS_SCHEMA_OWNER_PASSWORD
\getenv runtime_password FIATLESS_RUNTIME_PASSWORD
\getenv admin_password FIATLESS_ADMIN_PASSWORD

SELECT format(
  'CREATE ROLE fiatless_schema_owner LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'schema_owner_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fiatless_schema_owner')
\gexec

SELECT format(
  'CREATE ROLE fiatless_runtime LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'runtime_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fiatless_runtime')
\gexec

SELECT format(
  'CREATE ROLE fiatless_admin LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L',
  :'admin_password'
)
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fiatless_admin')
\gexec

\gexec

ALTER ROLE fiatless_schema_owner WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'schema_owner_password' VALID UNTIL 'infinity';
ALTER ROLE fiatless_runtime WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'runtime_password' VALID UNTIL 'infinity';
ALTER ROLE fiatless_admin WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'admin_password' VALID UNTIL 'infinity';
-- On the role, since a pooler can drop the console's own -c jit=off startup option without a word.
ALTER ROLE fiatless_admin SET jit = off;
-- A read whose page or client gave up frees its connection; the console's scale tests hold its reads inside this.
ALTER ROLE fiatless_admin SET statement_timeout = '60s';

SELECT format('REVOKE %I FROM %I', granted.rolname, member.rolname)
FROM pg_auth_members AS membership
JOIN pg_roles AS granted ON granted.oid = membership.roleid
JOIN pg_roles AS member ON member.oid = membership.member
WHERE granted.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin')
   OR member.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin')
\gexec

SELECT format('CREATE DATABASE %I OWNER fiatless_schema_owner', :'db_name')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'db_name')
\gexec

ALTER DATABASE :"db_name" OWNER TO fiatless_schema_owner;
-- The roles too: a reused database keeps any CREATE or TEMPORARY granted to them directly.
REVOKE ALL ON DATABASE :"db_name" FROM PUBLIC, fiatless_runtime, fiatless_admin;
GRANT CONNECT ON DATABASE :"db_name" TO fiatless_schema_owner, fiatless_runtime, fiatless_admin;
SQL

# Inside the database: its public schema is the schema owner's, and no other role creates in it.
psql -X --dbname="$DB_NAME" --set=ON_ERROR_STOP=1 <<'SQL'
ALTER SCHEMA public OWNER TO fiatless_schema_owner;
REVOKE CREATE ON SCHEMA public FROM PUBLIC, fiatless_runtime, fiatless_admin;
SQL
