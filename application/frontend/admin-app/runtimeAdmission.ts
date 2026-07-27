export type AdminRuntimeMode = "testnet" | "mainnet";

export interface AdminRuntimeEnvironment {
  readonly DATABASE_URL?: string;
  readonly MODE?: string;
}

export interface AdminRuntimeConfig {
  readonly databaseUrl: string;
  readonly mode: AdminRuntimeMode;
}

const DATABASE_POLICY_ERROR =
  "DATABASE_URL does not satisfy the AdminForth database identity/TLS policy.";

export function readAdminRuntimeConfig(
  environment: AdminRuntimeEnvironment,
): AdminRuntimeConfig {
  const mode = environment.MODE;
  if (mode !== "testnet" && mode !== "mainnet") {
    throw new Error("MODE must be exactly testnet or mainnet.");
  }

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
