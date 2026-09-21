/**
 * Which network this deployment signs against, resolved from an injection's
 * `meta`.
 *
 * This exists because the answer was written twice and one copy was wrong.
 * `ModeBadge.vue` read `meta.mode`, which the header injection supplies;
 * `LoginMode.vue` instead sniffed `brandName` for the substring "mainnet" —
 * and `brandName` is the literal "Fiatless", so the login pill read "Testnet"
 * on every deployment including a real mainnet one. It failed toward the
 * reassuring label, which is the one direction this console must never fail in.
 *
 * One function, one test, both components. A mode is a closed set of two, so
 * anything that is not exactly "mainnet" is treated as testnet: an unreadable
 * or missing mode resolves to the side that warns rather than the side that
 * reassures.
 */
export type DeploymentMode = "mainnet" | "testnet";

export function resolveDeploymentMode(meta?: { mode?: unknown } | null): DeploymentMode {
  const raw = meta?.mode;
  if (typeof raw !== "string") return "testnet";
  return raw.trim().toLowerCase() === "mainnet" ? "mainnet" : "testnet";
}

export function deploymentModeLabel(mode: DeploymentMode): string {
  return mode === "mainnet" ? "Mainnet" : "Testnet";
}
