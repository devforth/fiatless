// Which blockchains a console in this mode may show; enforced server-side, since mixing networks misstates money.

import type { AdminRuntimeMode } from "../../src/runtimeAdmission.js";

export const MAINNET_NETWORK = "MAINNET";

// Exact match only, and testnets are "anything else": a new testnet name must never pass as mainnet.
export function isMainnetNetwork(network: unknown): boolean {
  return network === MAINNET_NETWORK;
}

// A console-added EVM network: only this deployment stages one, and the API refuses one staged for the other mode.
export const DYNAMIC_EVM_NETWORK = "EVM";

export function inDeploymentMode(network: unknown, mainnet: boolean): boolean {
  return network === DYNAMIC_EVM_NETWORK || isMainnetNetwork(network) === mainnet;
}

// An empty list means "nothing qualifies": callers must filter to nothing, never drop the filter.
export function inModeBlockchainIds(
  mode: AdminRuntimeMode,
  rows: readonly { id?: unknown; network?: unknown }[],
): string[] {
  return collectInModeIds(mode, rows);
}

// The postgres connector renders an empty IN as "IN ()", a syntax error; the nil uuid matches nothing instead.
export const NO_BLOCKCHAIN = "00000000-0000-0000-0000-000000000000";

export const NETWORK_MODE_FIELD = "network_mode";

export const NETWORK_MODE_ENUM = [
  { value: "testnet", label: "Testnet" },
  { value: "mainnet", label: "Mainnet" },
] as const;

// A cleared or invalid choice falls back to the deployment's own mode, never to every network.
export function requestedNetworkMode(filters: unknown, fallback: AdminRuntimeMode): AdminRuntimeMode {
  if (!Array.isArray(filters)) return fallback;
  for (const filter of filters) {
    if (filter?.field !== NETWORK_MODE_FIELD) continue;
    if (filter?.value === "mainnet" || filter?.value === "testnet") return filter.value;
  }
  return fallback;
}

export function modeBlockchainFilterValue(
  mode: AdminRuntimeMode,
  rows: readonly { id?: unknown; network?: unknown }[],
): string[] {
  const ids = collectInModeIds(mode, rows);
  return ids.length > 0 ? ids : [NO_BLOCKCHAIN];
}

function collectInModeIds(mode: AdminRuntimeMode, rows: readonly { id?: unknown; network?: unknown }[]): string[] {
  if (mode !== "mainnet" && mode !== "testnet") return [];
  const wantMainnet = mode === "mainnet";
  const ids: string[] = [];
  for (const row of rows) {
    if (typeof row?.id !== "string" || row.id.length === 0) continue;
    if (inDeploymentMode(row.network, wantMainnet)) ids.push(row.id);
  }
  return ids;
}
