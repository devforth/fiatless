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
