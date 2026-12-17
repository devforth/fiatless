#!/bin/bash
#
# fiatless on the image's PATH: the api's binary, as fiatless, given what an install on this volume generated for each
# setting you left unset: the embedded database's runtime role, WEBHOOK_SIGNING_KEY, and the console's key in
# API_AUTH_KEYS_JSON beside yours. The api starts through it, and so does a command run with docker exec <container>
# fiatless <command>.
set -euo pipefail

readonly data=/var/lib/fiatless
readonly secrets=$data/secrets

unset_setting() {
    local file=$1_FILE
    [[ -z ${!1:-} && -z ${!file:-} ]]
}

if [[ -e $data/postgres ]] && unset_setting DATABASE_URL && unset_setting DATABASE_DSN &&
    [[ -z ${DATABASE_HOST:-} ]]; then
    export DATABASE_HOST=/run/fiatless DATABASE_PORT=5432 DATABASE_NAME=fiatless DATABASE_USER=fiatless_runtime
    unset_setting DATABASE_PASSWORD && export DATABASE_PASSWORD_FILE=$secrets/runtime-password
fi

if [[ -s $secrets/webhook-signing-key ]] && unset_setting WEBHOOK_SIGNING_KEY; then
    export WEBHOOK_SIGNING_KEY_FILE=$secrets/webhook-signing-key
fi

# The console's key, unless you gave the console your own: its digest joins your keys, with what the console's pages use.
if [[ -s $secrets/console-api-key.sha256 ]] && unset_setting FIATLESS_API_KEY; then
    if [[ -n ${API_AUTH_KEYS_JSON_FILE:-} ]]; then
        API_AUTH_KEYS_JSON=$(<"$API_AUTH_KEYS_JSON_FILE")
        unset API_AUTH_KEYS_JSON_FILE
    fi
    digest=$(<"$secrets/console-api-key.sha256")
    API_AUTH_KEYS_JSON=$(KEYS="${API_AUTH_KEYS_JSON:-}" DIGEST=$digest node -e '
        let keys = [];
        try { keys = process.env.KEYS.trim() === "" ? [] : JSON.parse(process.env.KEYS); } catch { keys = null; }
        if (!Array.isArray(keys)) {
            const quoted = /^\s*["\x27]/.test(process.env.KEYS);
            console.error("API_AUTH_KEYS_JSON is not a JSON array of keys, so the console key cannot join it" +
                (quoted ? ": write the array bare, since an env file keeps the quotes a shell strips" : ""));
            process.exit(1);
        }
        keys.push({ id: "fiatless-console", sha256: process.env.DIGEST,
            scopes: ["ledger:read", "wallets:write", "webhooks:manage", "admin:sweep", "admin:chains"] });
        process.stdout.write(JSON.stringify(keys));')
    export API_AUTH_KEYS_JSON
fi

((EUID != 0)) || exec su-exec fiatless /app/fiatless "$@"
exec /app/fiatless "$@"
