#!/bin/sh

cd /code/

if [ -z "${DATABASE_URL:-}" ]; then
  echo "DATABASE_URL is required" >&2
  exit 1
fi
case "${MODE:-}" in
  testnet|mainnet) ;;
  *)
    echo "MODE must be exactly testnet or mainnet" >&2
    exit 1
    ;;
esac
if ! node -e '
try {
  const url = new URL(process.env.DATABASE_URL);
  const query = [...url.searchParams.entries()];
  const userOverrides = query.filter(([key]) => key.toLowerCase() === "user");
  const sslModes = query.filter(([key]) => key.toLowerCase() === "sslmode");
  const username = decodeURIComponent(url.username);
  if (!["postgres:", "postgresql:"].includes(url.protocol) || username !== "fiatless_admin" || userOverrides.length !== 0) process.exit(1);
  if (process.env.MODE === "mainnet" && (sslModes.length !== 1 || sslModes[0][0] !== "sslmode" || sslModes[0][1] !== "verify-full")) process.exit(1);
} catch {
  process.exit(1);
}
'; then
  echo "DATABASE_URL does not satisfy the AdminForth database identity/TLS policy" >&2
  exit 1
fi
export DATABASE_URL
export MODE
export NODE_ENV="${NODE_ENV:-production}"
if [ -z "${ADMINFORTH_SECRET:-}" ]; then
  echo "ADMINFORTH_SECRET is required" >&2
  exit 1
fi
export ADMINFORTH_SECRET

exec npm run prod
