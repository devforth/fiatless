// Anything but exactly "mainnet" is testnet: an unreadable mode must resolve to the side that warns.
export type DeploymentMode = "mainnet" | "testnet";

export function resolveDeploymentMode(meta?: { mode?: unknown } | null): DeploymentMode {
  const raw = meta?.mode;
  if (typeof raw !== "string") return "testnet";
  return raw.trim().toLowerCase() === "mainnet" ? "mainnet" : "testnet";
}

export function deploymentModeLabel(mode: DeploymentMode): string {
  return mode === "mainnet" ? "Mainnet" : "Testnet";
}

// The API's startup warning, here too. Silent only on exactly testnet, so an unreadable mode still warns.
export function seedCustodyWarning(meta?: { mode?: unknown } | null): string {
  const raw = meta?.mode;
  if (typeof raw === "string" && raw.trim().toLowerCase() === "testnet") return "";
  return "The API process holds each network's wallet seed phrase: anyone with access to its server or " +
    "environment can take every deposit and treasury balance. An external signer is planned.";
}
