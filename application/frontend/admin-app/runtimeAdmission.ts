export type AdminRuntimeMode = "testnet" | "mainnet";

export interface AdminRuntimeEnvironment {
  readonly DATABASE_URL?: string;
  readonly MODE?: string;
  readonly ADMINFORTH_SECRET?: string;
}

export interface AdminRuntimeConfig {
  readonly databaseUrl: string;
  readonly mode: AdminRuntimeMode;
}

const DATABASE_POLICY_ERROR =
  "DATABASE_URL does not satisfy the AdminForth database identity/TLS policy.";

/**
 * Session-secret rules.
 *
 * AdminForth checks only that ADMINFORTH_SECRET is non-empty. That accepts
 * every value this repository ships as a placeholder — the local compose
 * default `local-development-secret-change-me` among them — and the secret
 * signs the session cookie of the console that administers a money system. A
 * guessed secret is a forged operator session.
 *
 * Testnet keeps a low floor so a local stack still boots; mainnet demands
 * length, variety, and the absence of any marker that says "nobody chose this".
 */
const SECRET_MINIMUM_LENGTH = { mainnet: 32, testnet: 16 } as const;
const SECRET_MINIMUM_DISTINCT_CHARACTERS = 12;
const SECRET_PLACEHOLDER_MARKERS = [
  "change",
  "development",
  "example",
  "fiatless",
  "insecure",
  "local",
  "notforproduction",
  "placeholder",
  "sample",
  "secretsecret",
  "test",
  "todo",
];

function assertStrongSessionSecret(
  secret: string | undefined,
  mode: AdminRuntimeMode,
): void {
  if (secret === undefined || secret.trim() === "") {
    throw new Error("ADMINFORTH_SECRET is required.");
  }
  if (secret !== secret.trim()) {
    throw new Error("ADMINFORTH_SECRET must not have leading or trailing whitespace.");
  }
  const minimum = SECRET_MINIMUM_LENGTH[mode];
  if ([...secret].length < minimum) {
    throw new Error(
      `ADMINFORTH_SECRET must be at least ${minimum} characters in ${mode} mode.`,
    );
  }
  if (mode !== "mainnet") return;

  // Markers first: a placeholder is usually also low-variety, and "this looks
  // like the value you copied from the example file" is the more actionable of
  // the two messages.
  const normalized = secret.toLowerCase().replace(/[^a-z0-9]/g, "");
  if (SECRET_PLACEHOLDER_MARKERS.some((marker) => normalized.includes(marker))) {
    throw new Error(
      "ADMINFORTH_SECRET looks like a placeholder; use a unique generated secret.",
    );
  }
  if (new Set(secret).size < SECRET_MINIMUM_DISTINCT_CHARACTERS) {
    throw new Error(
      "ADMINFORTH_SECRET has too little variety to be a generated secret.",
    );
  }
}

export function readAdminRuntimeConfig(
  environment: AdminRuntimeEnvironment,
): AdminRuntimeConfig {
  const mode = environment.MODE;
  if (mode !== "testnet" && mode !== "mainnet") {
    throw new Error("MODE must be exactly testnet or mainnet.");
  }
  // Deliberately not returned. The secret is read here to be refused, not to be
  // carried around; AdminForth takes it from the environment itself.
  assertStrongSessionSecret(environment.ADMINFORTH_SECRET, mode);

  const databaseUrl = environment.DATABASE_URL;
  if (!databaseUrl) {
    throw new Error("DATABASE_URL is required.");
  }

  try {
    const url = new URL(databaseUrl);
    const query = [...url.searchParams.entries()];
    const userOverrides = query.filter(([key]) => key.toLowerCase() === "user");
    const sslModes = query.filter(([key]) => key.toLowerCase() === "sslmode");
    const username = decodeURIComponent(url.username);

    if (
      (url.protocol !== "postgres:" && url.protocol !== "postgresql:") ||
      username !== "fiatless_admin" ||
      userOverrides.length !== 0
    ) {
      throw new Error(DATABASE_POLICY_ERROR);
    }
    if (
      mode === "mainnet" &&
      (sslModes.length !== 1 ||
        sslModes[0][0] !== "sslmode" ||
        sslModes[0][1] !== "verify-full")
    ) {
      throw new Error(DATABASE_POLICY_ERROR);
    }
  } catch {
    throw new Error(DATABASE_POLICY_ERROR);
  }

  return { databaseUrl, mode };
}
