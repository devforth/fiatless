#!/usr/bin/env bash
#
# admin-offline-start.sh <fiatless image> [docker run options...] — SS-01: the image's console starts with no network
# but its database's loopback, under the production composition's read_only, tmpfs, cap_drop and security_opt, on
# testnet, on mainnet and with the assistant, each under the one admission rule, and must turn healthy. Its SPA ships
# built, so a start that would run npm refuses instead. The options go to every console run. The same image's
# fiatless migrate builds the schema, and its api, under the api's isolation, must turn healthy too.
set -euo pipefail

image=${1:?usage: admin-offline-start.sh <fiatless image> [docker run options...]}
shift
options=("$@")
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
postgres=$(sed -n 's/^[[:space:]]*PostgresImage = "\(postgres:[^"]*\)"$/\1/p' "$root/application/backend/internal/testutil/db.go")
[[ -n $postgres ]] || { echo "no PostgresImage in internal/testutil/db.go" >&2; exit 1; }
run=fiatless-offline-$$
work=$(mktemp -d)
password=$(openssl rand -hex 16)
cleanup() { docker rm -fv "$run-admin" "$run-api" "$run-pg" >/dev/null 2>&1 || true; rm -rf "$work"; }
trap cleanup EXIT

# isolation <service> <array>: the service's isolation exactly as the production composition renders it, from its
# fixture inputs.
isolation() {
    local -n into=$2
    local spec value
    spec=$(cd "$root/application/deploy/production" &&
        docker compose --env-file fixture.env -f compose.yml config --format json | jq -c ".services.$1")
    into=()
    [[ $(jq -r '.read_only' <<<"$spec") == true ]] && into+=(--read-only)
    while read -r value; do into+=(--tmpfs "$value"); done < <(jq -r '.tmpfs[]?' <<<"$spec")
    while read -r value; do into+=(--cap-drop "$value"); done < <(jq -r '.cap_drop[]?' <<<"$spec")
    while read -r value; do into+=(--security-opt "$value"); done < <(jq -r '.security_opt[]?' <<<"$spec")
}
isolation admin flags
echo "the console runs with: ${flags[*]}"

# A namespace whose only interface is loopback: the console joins it, so it reaches the database and nothing else.
docker run -d --name "$run-pg" --network none -e POSTGRES_USER=bootstrap -e POSTGRES_PASSWORD="$password" \
    -e POSTGRES_DB=postgres "$postgres" >/dev/null
for _ in $(seq 60); do
    docker exec "$run-pg" pg_isready -q -h 127.0.0.1 -U bootstrap -d postgres 2>/dev/null && break
    sleep 1
done
psql() { docker exec -e PGPASSWORD="$password" "$run-pg" psql -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -U bootstrap "$@"; }

# TLS under a CA of the run's own: both modes take the database over sslmode=verify-full only.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=offline start CA" \
    -keyout "$work/ca.key" -out "$work/ca.pem" 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj "/CN=localhost" -keyout "$work/server.key" -out "$work/server.csr" 2>/dev/null
openssl x509 -req -in "$work/server.csr" -CA "$work/ca.pem" -CAkey "$work/ca.key" -CAcreateserial -days 1 \
    -extfile <(printf 'subjectAltName=DNS:localhost\n') -out "$work/server.crt" 2>/dev/null
docker cp "$work/server.crt" "$run-pg:/var/lib/postgresql/server.crt" >/dev/null
docker cp "$work/server.key" "$run-pg:/var/lib/postgresql/server.key" >/dev/null
docker exec "$run-pg" sh -c 'chown postgres:postgres /var/lib/postgresql/server.* && chmod 0600 /var/lib/postgresql/server.key'
psql -d postgres -c "ALTER SYSTEM SET ssl_cert_file = '/var/lib/postgresql/server.crt'" \
    -c "ALTER SYSTEM SET ssl_key_file = '/var/lib/postgresql/server.key'" -c "ALTER SYSTEM SET ssl = on" \
    -c "SELECT pg_reload_conf()" >/dev/null
mkdir -m 0755 "$work/secrets"
cp "$work/ca.pem" "$work/secrets/database-ca.pem"
chmod 0644 "$work/secrets/database-ca.pem"

docker cp "$root/application/deploy/bootstrap-db-roles.sh" "$run-pg:/tmp/bootstrap.sh" >/dev/null
docker exec -e FIATLESS_ALLOW_LOCAL_ROLE_BOOTSTRAP=true -e FIATLESS_SCHEMA_OWNER_PASSWORD="$password" \
    -e FIATLESS_RUNTIME_PASSWORD="$password" -e FIATLESS_ADMIN_PASSWORD="$password" -e POSTGRES_DB=fiatless \
    -e PGHOST=127.0.0.1 -e PGUSER=bootstrap -e PGPASSWORD="$password" "$run-pg" sh /tmp/bootstrap.sh >/dev/null
docker run --rm --network "container:$run-pg" -v "$work/secrets:/run/secrets/fiatless_migrate:ro" "$image" migrate \
    -database="postgres://fiatless_schema_owner:$password@localhost:5432/fiatless?sslmode=verify-full&sslrootcert=/run/secrets/fiatless_migrate/database-ca.pem" \
    up >/dev/null

start() {
    local name=$1 mode=$2 status logs
    local url="postgres://fiatless_admin:$password@localhost:5432/fiatless?sslmode=verify-full&sslrootcert=/run/secrets/fiatless_admin/database-ca.pem"
    shift 2
    docker run -d --name "$run-admin" --network "container:$run-pg" "${flags[@]}" \
        -v "$work/secrets:/run/secrets/fiatless_admin:ro" -e MODE="$mode" -e DATABASE_URL="$url" \
        -e ADMINFORTH_SECRET="$(openssl rand -hex 32)" -e ADMINFORTH_BOOTSTRAP_EMAIL=owner@offline-start.invalid \
        -e ADMINFORTH_BOOTSTRAP_PASSWORD="$(openssl rand -hex 24)" -e ADMINFORTH_CLIENT_IP_HEADER=X-Offline-Client-Ip \
        -e CONSOLE_CSP_REPORT_ONLY=0 -e FIATLESS_BASE_URL=http://127.0.0.1:8080 -e FIATLESS_API_KEY="$password" \
        "$@" "${options[@]}" "$image" console >/dev/null
    status=starting
    for _ in $(seq 150); do
        status=$(docker inspect -f '{{if .State.Running}}{{.State.Health.Status}}{{else}}exited{{end}}' "$run-admin")
        [[ $status == healthy || $status == exited ]] && break
        sleep 2
    done
    logs=$(docker logs "$run-admin" 2>&1)
    if [[ $status != healthy ]] || ! grep -q 'Skipping AdminForth SPA bundling' <<<"$logs"; then
        printf 'FAIL %s: the console is %s; it must serve the SPA it shipped, offline:\n%s\n' "$name" "$status" \
            "$(tail -n 40 <<<"$logs")" >&2
        return 1
    fi
    echo "ok   $name: healthy with no network, its SPA served as the image built it"
    docker rm -fv "$run-admin" >/dev/null
}

start testnet testnet
start mainnet mainnet
# A key turns the assistant on, which serves the image's other SPA; no model is asked anything at start.
start "mainnet with the assistant" mainnet -e ANTHROPIC_API_KEY=offline-start-not-a-key

# The image's health check reads which part runs from PID 1's command line, so a read-only root holds no note of it.
isolation api api_flags
echo "the api runs with: ${api_flags[*]}"
docker run -d --name "$run-api" --network "container:$run-pg" "${api_flags[@]}" \
    -v "$work/secrets:/run/secrets/fiatless_api:ro" -e MODE=testnet -e DATABASE_HOST=localhost \
    -e DATABASE_NAME=fiatless -e DATABASE_USER=fiatless_runtime -e DATABASE_PASSWORD="$password" \
    -e DATABASE_SSLROOTCERT=/run/secrets/fiatless_api/database-ca.pem \
    -e "API_AUTH_KEYS_JSON=[{\"id\":\"offline-start\",\"sha256\":\"$(openssl rand -hex 32)\",\"scopes\":[\"ledger:read\"]}]" \
    -e WEBHOOK_SIGNING_KEY="$(openssl rand 32 | base64 | tr '+/' '-_' | tr -d '=\n')" "$image" api >/dev/null
status=starting
for _ in $(seq 150); do
    status=$(docker inspect -f '{{if .State.Running}}{{.State.Health.Status}}{{else}}exited{{end}}' "$run-api")
    [[ $status == healthy || $status == exited ]] && break
    sleep 2
done
if [[ $status != healthy ]]; then
    printf 'FAIL the api: it is %s under its isolation; it must turn healthy:\n%s\n' "$status" \
        "$(docker logs "$run-api" 2>&1 | tail -n 40)" >&2
    exit 1
fi
echo "ok   the api: healthy under its isolation, with no network"
