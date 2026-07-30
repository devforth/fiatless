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
  fiatless_schema_owner|fiatless_runtime|fiatless_admin|fiatless_sweep_writer)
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

# This local/demo-only cutover resets role passwords and public-object owners.
# Production roles and ownership require a separately reviewed operator runbook.
# Role names are fixed because the v1 baseline verifies this exact trust boundary
# (baseline version 8; migration 24 in the pre-v1 stream).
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

SELECT 'CREATE ROLE fiatless_sweep_writer NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'fiatless_sweep_writer')
\gexec

ALTER ROLE fiatless_schema_owner WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'schema_owner_password' VALID UNTIL 'infinity';
ALTER ROLE fiatless_runtime WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'runtime_password' VALID UNTIL 'infinity';
ALTER ROLE fiatless_admin WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD :'admin_password' VALID UNTIL 'infinity';
ALTER ROLE fiatless_sweep_writer WITH NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS;

SELECT format('REVOKE %I FROM %I', granted.rolname, member.rolname)
FROM pg_auth_members AS membership
JOIN pg_roles AS granted ON granted.oid = membership.roleid
JOIN pg_roles AS member ON member.oid = membership.member
WHERE granted.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin', 'fiatless_sweep_writer')
   OR member.rolname IN ('fiatless_schema_owner', 'fiatless_runtime', 'fiatless_admin', 'fiatless_sweep_writer')
\gexec

SELECT format('CREATE DATABASE %I OWNER fiatless_schema_owner', :'db_name')
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'db_name')
\gexec

ALTER DATABASE :"db_name" OWNER TO fiatless_schema_owner;
REVOKE ALL ON DATABASE :"db_name" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"db_name" TO fiatless_schema_owner, fiatless_runtime, fiatless_admin;
SQL

# Upgrade local/demo databases created by the former shared owner. Limit the
# ownership cutover to application objects in public; never reassign system
# objects owned by the PostgreSQL bootstrap superuser.
psql -X --dbname="$DB_NAME" --set=ON_ERROR_STOP=1 <<'SQL'
ALTER SCHEMA public OWNER TO fiatless_schema_owner;

SELECT format(
  'ALTER %s %I.%I OWNER TO fiatless_schema_owner',
  CASE c.relkind
    WHEN 'S' THEN 'SEQUENCE'
    WHEN 'v' THEN 'VIEW'
    WHEN 'm' THEN 'MATERIALIZED VIEW'
    WHEN 'f' THEN 'FOREIGN TABLE'
    ELSE 'TABLE'
  END,
  n.nspname,
  c.relname
)
FROM pg_class AS c
JOIN pg_namespace AS n ON n.oid = c.relnamespace
WHERE n.nspname = 'public'
  AND c.relkind IN ('r', 'p', 'S', 'v', 'm', 'f')
ORDER BY c.relkind, c.relname
\gexec

SELECT format(
  'ALTER %s %s OWNER TO fiatless_schema_owner',
  CASE p.prokind WHEN 'a' THEN 'AGGREGATE' WHEN 'p' THEN 'PROCEDURE' ELSE 'FUNCTION' END,
  p.oid::regprocedure
)
FROM pg_proc AS p
JOIN pg_namespace AS n ON n.oid = p.pronamespace
WHERE n.nspname = 'public'
ORDER BY p.oid
\gexec

SELECT format(
  'ALTER %s %I.%I OWNER TO fiatless_schema_owner',
  CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END,
  n.nspname,
  t.typname
)
FROM pg_type AS t
JOIN pg_namespace AS n ON n.oid = t.typnamespace
LEFT JOIN pg_class AS c ON c.oid = t.typrelid
WHERE n.nspname = 'public'
  AND (t.typtype IN ('d', 'e') OR (t.typtype = 'c' AND c.relkind = 'c'))
ORDER BY t.oid
\gexec
SQL
