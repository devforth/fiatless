// Anything but exactly "mainnet" is testnet: an unreadable mode must resolve to the side that warns.
export type DeploymentMode = "mainnet" | "testnet";

export function resolveDeploymentMode(meta?: { mode?: unknown } | null): DeploymentMode {
  const raw = meta?.mode;
  if (typeof raw !== "string") return "testnet";
  return raw.trim().toLowerCase() === "mainnet" ? "mainnet" : "testnet";
}

type ModeCarrier = { meta?: { mode?: unknown } | null } | null | undefined;

// One SPA serves both modes (index.ts), so a page reads the mode from /get_config: the login panel's meta carries it.
export function runtimeModeMeta(
  config?: { loginPageInjections?: { panelHeader?: readonly ModeCarrier[] | null } | null } | null,
): { mode?: unknown } {
  return { mode: config?.loginPageInjections?.panelHeader?.find((injection) => injection?.meta?.mode !== undefined)?.meta?.mode };
}

export function deploymentModeLabel(mode: DeploymentMode): string {
  return mode === "mainnet" ? "Mainnet" : "Testnet";
}

// Testnet coins are valued at mainnet prices, so every page that can show dollars carries this plate in its header.
// Empty only on exactly mainnet: an unreadable mode keeps the plate.
export function testnetPlate(meta?: { mode?: unknown } | null): string {
  return resolveDeploymentMode(meta) === "mainnet" ? "" : "Testnet · not real money";
}

export const TESTNET_PRICES = "Testnet coins are not real money; dollar figures use mainnet prices.";

// The API's startup warning, here too. Silent only on exactly testnet, so an unreadable mode still warns.
export function seedCustodyWarning(meta?: { mode?: unknown } | null): string {
  const raw = meta?.mode;
  if (typeof raw === "string" && raw.trim().toLowerCase() === "testnet") return "";
  return "The API process holds each network's wallet seed phrase: anyone with access to its server or " +
    "environment can take every deposit and treasury balance. An external signer is planned.";
}
