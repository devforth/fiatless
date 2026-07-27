#!/bin/sh
set -e

ENV_FILE=/var/secrets/fiatless.env
SECRETS_DIR=$(dirname "$ENV_FILE")
MODE=${MODE:-testnet}
DEFAULT_PROJECT_ID=00000000-0000-0000-0000-000000000001

if [ "$MODE" != testnet ]; then
    echo "the all-in-one demo image only supports MODE=testnet" >&2
    exit 1
fi

# Capture explicitly injected auth before loading persisted demo secrets.
EXTERNAL_API_AUTH_KEYS_JSON=${API_AUTH_KEYS_JSON:-}
EXTERNAL_API_CURSOR_HMAC_KEY=${API_CURSOR_HMAC_KEY:-}
EXTERNAL_FIATLESS_API_KEY=${FIATLESS_API_KEY:-}
EXTERNAL_ADMINFORTH_BOOTSTRAP_EMAIL=${ADMINFORTH_BOOTSTRAP_EMAIL:-}
EXTERNAL_ADMINFORTH_BOOTSTRAP_PASSWORD=${ADMINFORTH_BOOTSTRAP_PASSWORD:-}
EXTERNAL_ADMINFORTH_SECRET=${ADMINFORTH_SECRET:-}
EXTERNAL_SCHEMA_OWNER_PASSWORD=${FIATLESS_SCHEMA_OWNER_PASSWORD:-}
EXTERNAL_RUNTIME_PASSWORD=${FIATLESS_RUNTIME_PASSWORD:-}
EXTERNAL_ADMIN_PASSWORD=${FIATLESS_ADMIN_PASSWORD:-}

mkdir -p "$SECRETS_DIR"
chown root:root "$SECRETS_DIR"
chmod 700 "$SECRETS_DIR"
umask 077

if [ -f "$ENV_FILE" ]; then
    # shellcheck disable=SC1090
    . "$ENV_FILE"

    if [ -n "${API_AUTH_KEYS_JSON_B64:-}" ]; then
        API_AUTH_KEYS_JSON=$(printf '%s' "$API_AUTH_KEYS_JSON_B64" | base64 -d)
    fi
    if [ -n "${API_CURSOR_HMAC_KEY_B64:-}" ]; then
        API_CURSOR_HMAC_KEY=$(printf '%s' "$API_CURSOR_HMAC_KEY_B64" | base64 -d)
    fi
    if [ -n "${FIATLESS_API_KEY_B64:-}" ]; then
        FIATLESS_API_KEY=$(printf '%s' "$FIATLESS_API_KEY_B64" | base64 -d)
    fi
    if [ -n "${ADMINFORTH_BOOTSTRAP_EMAIL_B64:-}" ]; then
        ADMINFORTH_BOOTSTRAP_EMAIL=$(printf '%s' "$ADMINFORTH_BOOTSTRAP_EMAIL_B64" | base64 -d)
    fi
    if [ -n "${ADMINFORTH_BOOTSTRAP_PASSWORD_B64:-}" ]; then
        ADMINFORTH_BOOTSTRAP_PASSWORD=$(printf '%s' "$ADMINFORTH_BOOTSTRAP_PASSWORD_B64" | base64 -d)
    fi
    if [ -n "${ADMINFORTH_SECRET_B64:-}" ]; then
        ADMINFORTH_SECRET=$(printf '%s' "$ADMINFORTH_SECRET_B64" | base64 -d)
    fi
    if [ -n "${FIATLESS_SCHEMA_OWNER_PASSWORD_B64:-}" ]; then
        FIATLESS_SCHEMA_OWNER_PASSWORD=$(printf '%s' "$FIATLESS_SCHEMA_OWNER_PASSWORD_B64" | base64 -d)
    fi
    if [ -n "${FIATLESS_RUNTIME_PASSWORD_B64:-}" ]; then
        FIATLESS_RUNTIME_PASSWORD=$(printf '%s' "$FIATLESS_RUNTIME_PASSWORD_B64" | base64 -d)
    fi
    if [ -n "${FIATLESS_ADMIN_PASSWORD_B64:-}" ]; then
        FIATLESS_ADMIN_PASSWORD=$(printf '%s' "$FIATLESS_ADMIN_PASSWORD_B64" | base64 -d)
    fi
fi

DB_NAME=${DB_NAME:-fiatless}
case "$DB_NAME" in
    ''|*[!A-Za-z0-9_]*)
        echo "DB_NAME must contain only ASCII letters, digits, and underscores" >&2
        exit 1
        ;;
esac

[ -z "$EXTERNAL_SCHEMA_OWNER_PASSWORD" ] || FIATLESS_SCHEMA_OWNER_PASSWORD=$EXTERNAL_SCHEMA_OWNER_PASSWORD
[ -z "$EXTERNAL_RUNTIME_PASSWORD" ] || FIATLESS_RUNTIME_PASSWORD=$EXTERNAL_RUNTIME_PASSWORD
[ -z "$EXTERNAL_ADMIN_PASSWORD" ] || FIATLESS_ADMIN_PASSWORD=$EXTERNAL_ADMIN_PASSWORD
[ -z "$EXTERNAL_ADMINFORTH_SECRET" ] || ADMINFORTH_SECRET=$EXTERNAL_ADMINFORTH_SECRET
[ -z "$EXTERNAL_API_CURSOR_HMAC_KEY" ] || API_CURSOR_HMAC_KEY=$EXTERNAL_API_CURSOR_HMAC_KEY

FIATLESS_SCHEMA_OWNER_PASSWORD=${FIATLESS_SCHEMA_OWNER_PASSWORD:-$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')}
FIATLESS_RUNTIME_PASSWORD=${FIATLESS_RUNTIME_PASSWORD:-$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')}
FIATLESS_ADMIN_PASSWORD=${FIATLESS_ADMIN_PASSWORD:-$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')}
ADMINFORTH_SECRET=${ADMINFORTH_SECRET:-$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')}
API_CURSOR_HMAC_KEY=${API_CURSOR_HMAC_KEY:-$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '\n=')}
PORT=${PORT:-8080}
case "$PORT" in
    ''|*[!0-9]*|??????*)
        echo "PORT must be an integer from 1 through 65535" >&2
        exit 1
        ;;
esac
if [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
    echo "PORT must be an integer from 1 through 65535" >&2
    exit 1
fi

# Bootstrap credentials are consumed only when admin_users is empty.
if [ -n "$EXTERNAL_ADMINFORTH_BOOTSTRAP_EMAIL" ] || [ -n "$EXTERNAL_ADMINFORTH_BOOTSTRAP_PASSWORD" ]; then
    if [ -z "$EXTERNAL_ADMINFORTH_BOOTSTRAP_EMAIL" ] || [ -z "$EXTERNAL_ADMINFORTH_BOOTSTRAP_PASSWORD" ]; then
        echo "ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD must be supplied together" >&2
        exit 1
    fi
    ADMINFORTH_BOOTSTRAP_EMAIL=$EXTERNAL_ADMINFORTH_BOOTSTRAP_EMAIL
    ADMINFORTH_BOOTSTRAP_PASSWORD=$EXTERNAL_ADMINFORTH_BOOTSTRAP_PASSWORD
else
    ADMINFORTH_BOOTSTRAP_EMAIL=${ADMINFORTH_BOOTSTRAP_EMAIL:-admin@fiatless.local}
    ADMINFORTH_BOOTSTRAP_PASSWORD=${ADMINFORTH_BOOTSTRAP_PASSWORD:-$(head -c 32 /dev/urandom | base64 | tr -d '\n=')}
fi

# Runtime-provided values override persisted testnet/demo credentials, but must
# always arrive as a complete pair.
if [ -n "$EXTERNAL_API_AUTH_KEYS_JSON" ] || [ -n "$EXTERNAL_FIATLESS_API_KEY" ]; then
    if [ -z "$EXTERNAL_API_AUTH_KEYS_JSON" ] || [ -z "$EXTERNAL_FIATLESS_API_KEY" ]; then
        echo "API_AUTH_KEYS_JSON and FIATLESS_API_KEY must be supplied together" >&2
        exit 1
    fi
    API_AUTH_KEYS_JSON=$EXTERNAL_API_AUTH_KEYS_JSON
    FIATLESS_API_KEY=$EXTERNAL_FIATLESS_API_KEY
    API_AUTH_KEYS_SOURCE=operator
fi

if [ -z "${API_AUTH_KEYS_JSON:-}" ] || [ -z "${FIATLESS_API_KEY:-}" ]; then
    FIATLESS_API_KEY=$(head -c 32 /dev/urandom | base64 | tr -d '\n=')
    FIATLESS_API_KEY_SHA256=$(printf '%s' "$FIATLESS_API_KEY" | sha256sum | awk '{print $1}')
    API_AUTH_KEYS_JSON="[{\"id\":\"adminforth\",\"project_id\":\"$DEFAULT_PROJECT_ID\",\"sha256\":\"$FIATLESS_API_KEY_SHA256\",\"scopes\":[\"ledger:read\",\"wallets:write\",\"admin:sweep\",\"admin:chains\"]}]"
    API_AUTH_KEYS_SOURCE=generated
fi

# The backend validates the schema and scope vocabulary. Here, additionally
# prove that AdminForth's plaintext credential matches its configured digest.
FIATLESS_API_KEY_SHA256=$(printf '%s' "$FIATLESS_API_KEY" | sha256sum | awk '{print $1}')
if ! API_AUTH_KEYS_JSON="$API_AUTH_KEYS_JSON" FIATLESS_API_KEY_SHA256="$FIATLESS_API_KEY_SHA256" node -e '
const entries = JSON.parse(process.env.API_AUTH_KEYS_JSON ?? "");
const digest = process.env.FIATLESS_API_KEY_SHA256;
if (!Array.isArray(entries) || !entries.some((entry) => entry?.id === "adminforth" && entry?.sha256 === digest)) {
  process.exit(1);
}
'; then
    echo "FIATLESS_API_KEY does not match the adminforth API_AUTH_KEYS_JSON entry" >&2
    exit 1
fi

uri_encode() {
    node -e 'let value = ""; process.stdin.setEncoding("utf8"); process.stdin.on("data", chunk => value += chunk); process.stdin.on("end", () => process.stdout.write(encodeURIComponent(value).replace(/[!\x27()*]/g, char => `%${char.charCodeAt(0).toString(16).toUpperCase()}`)));'
}

SCHEMA_OWNER_PASSWORD_URI=$(printf '%s' "$FIATLESS_SCHEMA_OWNER_PASSWORD" | uri_encode)
RUNTIME_PASSWORD_URI=$(printf '%s' "$FIATLESS_RUNTIME_PASSWORD" | uri_encode)
ADMIN_PASSWORD_URI=$(printf '%s' "$FIATLESS_ADMIN_PASSWORD" | uri_encode)
DATABASE_DSN="postgres://fiatless_runtime:$RUNTIME_PASSWORD_URI@localhost:5432/$DB_NAME?sslmode=disable&TimeZone=UTC"
DATABASE_URL="postgres://fiatless_admin:$ADMIN_PASSWORD_URI@localhost:5432/$DB_NAME?sslmode=disable"
MIGRATION_DATABASE_URL="postgres://fiatless_schema_owner:$SCHEMA_OWNER_PASSWORD_URI@localhost:5432/$DB_NAME?sslmode=disable"

FIATLESS_SCHEMA_OWNER_PASSWORD_B64=$(printf '%s' "$FIATLESS_SCHEMA_OWNER_PASSWORD" | base64 | tr -d '\n')
FIATLESS_RUNTIME_PASSWORD_B64=$(printf '%s' "$FIATLESS_RUNTIME_PASSWORD" | base64 | tr -d '\n')
FIATLESS_ADMIN_PASSWORD_B64=$(printf '%s' "$FIATLESS_ADMIN_PASSWORD" | base64 | tr -d '\n')
ADMINFORTH_SECRET_B64=$(printf '%s' "$ADMINFORTH_SECRET" | base64 | tr -d '\n')
API_CURSOR_HMAC_KEY_B64=$(printf '%s' "$API_CURSOR_HMAC_KEY" | base64 | tr -d '\n')

# Persist the testnet/demo credentials across container recreation.
cat > "$ENV_FILE" <<EOF
PORT='$PORT'
DB_NAME='$DB_NAME'
FIATLESS_SCHEMA_OWNER_PASSWORD_B64='$FIATLESS_SCHEMA_OWNER_PASSWORD_B64'
FIATLESS_RUNTIME_PASSWORD_B64='$FIATLESS_RUNTIME_PASSWORD_B64'
FIATLESS_ADMIN_PASSWORD_B64='$FIATLESS_ADMIN_PASSWORD_B64'
ADMINFORTH_SECRET_B64='$ADMINFORTH_SECRET_B64'
API_CURSOR_HMAC_KEY_B64='$API_CURSOR_HMAC_KEY_B64'
DATABASE_DSN='$DATABASE_DSN'
DATABASE_URL='$DATABASE_URL'
EOF

API_AUTH_KEYS_JSON_B64=$(printf '%s' "$API_AUTH_KEYS_JSON" | base64 | tr -d '\n')
FIATLESS_API_KEY_B64=$(printf '%s' "$FIATLESS_API_KEY" | base64 | tr -d '\n')
ADMINFORTH_BOOTSTRAP_EMAIL_B64=$(printf '%s' "$ADMINFORTH_BOOTSTRAP_EMAIL" | base64 | tr -d '\n')
ADMINFORTH_BOOTSTRAP_PASSWORD_B64=$(printf '%s' "$ADMINFORTH_BOOTSTRAP_PASSWORD" | base64 | tr -d '\n')
cat >> "$ENV_FILE" <<EOF
API_AUTH_KEYS_JSON_B64='$API_AUTH_KEYS_JSON_B64'
FIATLESS_API_KEY_B64='$FIATLESS_API_KEY_B64'
API_AUTH_KEYS_SOURCE='${API_AUTH_KEYS_SOURCE:-operator}'
ADMINFORTH_BOOTSTRAP_EMAIL_B64='$ADMINFORTH_BOOTSTRAP_EMAIL_B64'
ADMINFORTH_BOOTSTRAP_PASSWORD_B64='$ADMINFORTH_BOOTSTRAP_PASSWORD_B64'
EOF
chmod 600 "$ENV_FILE"

export MODE PORT DATABASE_DSN DATABASE_URL MIGRATION_DATABASE_URL ADMINFORTH_SECRET
export ADMINFORTH_BOOTSTRAP_EMAIL ADMINFORTH_BOOTSTRAP_PASSWORD
export API_AUTH_KEYS_JSON API_CURSOR_HMAC_KEY FIATLESS_API_KEY
export DB_NAME POSTGRES_DB FIATLESS_SCHEMA_OWNER_PASSWORD FIATLESS_RUNTIME_PASSWORD FIATLESS_ADMIN_PASSWORD

# Ensure PostgreSQL data directory has correct permissions, initialize/migrate
# it, then hand all long-running processes to Supervisor.
chown -R postgres:postgres /var/lib/postgresql
/init-db.sh

# Supervisor and its API/AdminForth children must never inherit the migration
# owner credential or raw role passwords.
unset MIGRATION_DATABASE_URL FIATLESS_SCHEMA_OWNER_PASSWORD FIATLESS_RUNTIME_PASSWORD FIATLESS_ADMIN_PASSWORD
unset FIATLESS_SCHEMA_OWNER_PASSWORD_B64 FIATLESS_RUNTIME_PASSWORD_B64 FIATLESS_ADMIN_PASSWORD_B64
unset SCHEMA_OWNER_PASSWORD_URI RUNTIME_PASSWORD_URI ADMIN_PASSWORD_URI DB_USER DB_PASSWORD POSTGRES_PASSWORD
unset FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP IJSON_ENDPOINT PGHOST PGPORT PGUSER PGPASSWORD

if ps aux | grep postgres | grep -v grep > /dev/null; then
    echo "Ensuring PostgreSQL is stopped before supervisord starts it..."
    su postgres -c 'pg_ctl -D "$PGDATA" stop -m fast'
    sleep 2
fi

exec supervisord -c /etc/supervisor/supervisord.conf
