#!/bin/sh
set -e

ENV_FILE=/var/secrets/fiatless.env
if [ -f "$ENV_FILE" ]; then
  # shellcheck disable=SC1090
  . "$ENV_FILE"
fi

if [ -z "${FIATLESS_SCHEMA_OWNER_PASSWORD:-}" ] && [ -n "${FIATLESS_SCHEMA_OWNER_PASSWORD_B64:-}" ]; then
  FIATLESS_SCHEMA_OWNER_PASSWORD=$(printf '%s' "$FIATLESS_SCHEMA_OWNER_PASSWORD_B64" | base64 -d)
fi
if [ -z "${FIATLESS_RUNTIME_PASSWORD:-}" ] && [ -n "${FIATLESS_RUNTIME_PASSWORD_B64:-}" ]; then
  FIATLESS_RUNTIME_PASSWORD=$(printf '%s' "$FIATLESS_RUNTIME_PASSWORD_B64" | base64 -d)
fi
if [ -z "${FIATLESS_ADMIN_PASSWORD:-}" ] && [ -n "${FIATLESS_ADMIN_PASSWORD_B64:-}" ]; then
  FIATLESS_ADMIN_PASSWORD=$(printf '%s' "$FIATLESS_ADMIN_PASSWORD_B64" | base64 -d)
fi

: "${FIATLESS_SCHEMA_OWNER_PASSWORD:?FIATLESS_SCHEMA_OWNER_PASSWORD is required}"
: "${FIATLESS_RUNTIME_PASSWORD:?FIATLESS_RUNTIME_PASSWORD is required}"
: "${FIATLESS_ADMIN_PASSWORD:?FIATLESS_ADMIN_PASSWORD is required}"
: "${MIGRATION_DATABASE_URL:?MIGRATION_DATABASE_URL is required}"

POSTGRES_DB=${POSTGRES_DB:-${DB_NAME:-fiatless}}
export POSTGRES_DB FIATLESS_SCHEMA_OWNER_PASSWORD FIATLESS_RUNTIME_PASSWORD FIATLESS_ADMIN_PASSWORD
export FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true
: "${PGDATA:?PGDATA is required by the PostgreSQL image}"

# Check if PostgreSQL is initialized
if [ ! -s "$PGDATA/PG_VERSION" ]; then
  echo "Initializing PostgreSQL database..."
  # initdb defaults every method to `trust`, which nullifies the role boundary: the
  # four least-privilege roles it verifies are meaningless when any local
  # connection may claim any of them without a password. TCP (how the API,
  # AdminForth and migrations all connect) therefore demands scram-sha-256;
  # the Unix socket uses peer, so the OS postgres user still administers the
  # cluster without a password and role bootstrap below keeps working.
  su postgres -c 'initdb -D "$PGDATA" --auth-local=peer --auth-host=scram-sha-256'
fi

# Start PostgreSQL
echo "Starting PostgreSQL temporarily for initialization..."
su postgres -c 'pg_ctl -D "$PGDATA" -o "-c listen_addresses=*" start'

echo "Waiting for PostgreSQL to start..."
attempt=0
until su postgres -c "pg_isready -d postgres" >/dev/null 2>&1; do
  attempt=$((attempt + 1))
  if [ "$attempt" -ge 30 ]; then
    echo "PostgreSQL did not become ready" >&2
    exit 1
  fi
  sleep 1
done

echo "Provisioning database roles and ownership..."
unset PGHOST PGPASSWORD
export PGUSER=postgres
su postgres -c /bootstrap-db-roles.sh

echo "Running migrations..."
migrate -path=/app/migrations -database "$MIGRATION_DATABASE_URL" up

# Stop PostgreSQL (supervisord will start it)
echo "Stopping PostgreSQL after initialization..."
su postgres -c 'pg_ctl -D "$PGDATA" stop -m fast'
sleep 2
