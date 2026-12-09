import { AdminForthFilterOperators } from "adminforth";
import type { BeforeDataSourceRequestFunction, IAdminForth } from "adminforth";

import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { CHAIN_LOGO_ANNOTATION, EXPLORER_TX_ANNOTATION, foreignKeyOf } from "../../custom/shared/addressDisplay.js";
import { explorerTxUrl } from "../../custom/shared/explorerLink.js";
import {
  NETWORK_MODE_FIELD,
  modeBlockchainFilterValue,
  requestedNetworkMode,
} from "../../custom/shared/networkMode.js";

// network_mode is virtual: it becomes blockchain_id IN (...). Also on show, so another network's row is not reachable by URL.
// Fails closed: if the catalog cannot be read, refuse rather than show every network.
export function filterByNetworkMode(
  defaultMode: AdminRuntimeMode,
  unavailable = "Transactions are unavailable",
): BeforeDataSourceRequestFunction {
  return async ({ query, filtersTools, adminforth }) => {
    const mode = requestedNetworkMode(query?.filters, defaultMode);
    filtersTools.removeTopFilterIfExists(NETWORK_MODE_FIELD);
    let rows: Array<{ id?: unknown; network?: unknown }>;
    try {
      // Every network, uncapped: one past a cap would drop out of its own mode's list.
      rows = await adminforth.resource("blockchains").list([], undefined, undefined, undefined, ["id", "network"]);
    } catch (error: unknown) {
      // DB errors can name columns and roles: log the cause, show the operator a state.
      console.error(
        `network mode fence could not read blockchains: ${error instanceof Error ? error.message : String(error)}`,
      );
      return { ok: false, error: unavailable };
    }
    if (!Array.isArray(query.filters)) {
      query.filters = [];
    }
    query.filters.push({
      field: "blockchain_id",
      operator: AdminForthFilterOperators.IN,
      value: modeBlockchainFilterValue(mode, rows),
    });
    return { ok: true };
  };
}

// Sets the chain name, logo, explorer link and native coin the ledger screens read. Throws if the catalog is unreadable.
export async function annotateNetworks(rows: Record<string, unknown>[], adminforth: IAdminForth): Promise<void> {
  if (rows.length === 0) return;
  const [networks, families] = await Promise.all([
    adminforth
      .resource("blockchains")
      .list([], undefined, undefined, [], ["id", "chain_id", "name", "network", "explorer_url", "symbol"]),
    adminforth.resource("chains").list([], undefined, undefined, [], ["id", "code", "logo_url"]),
  ]);
  const familyById = new Map<string, { code: unknown; logo: unknown }>();
  for (const family of families) {
    if (typeof family?.id === "string") {
      familyById.set(family.id, { code: family.code, logo: family.logo_url });
    }
  }
  const byNetwork = new Map<
    string,
    { logo: unknown; code: unknown; name: unknown; network: unknown; explorer: unknown; symbol: unknown }
  >();
  for (const network of networks) {
    if (typeof network?.id !== "string") continue;
    const family = typeof network.chain_id === "string" ? familyById.get(network.chain_id) : undefined;
    byNetwork.set(network.id, {
      logo: family?.logo ?? null,
      code: family?.code ?? null,
      name: network.name,
      network: network.network,
      explorer: network.explorer_url ?? null,
      symbol: network.symbol ?? null,
    });
  }
  for (const row of rows) {
    // AdminForth has already rewritten this foreignResource column to { label, pk } here.
    const blockchainId = foreignKeyOf(row, "blockchain_id");
    const chain = blockchainId ? byNetwork.get(blockchainId) : undefined;
    row[CHAIN_LOGO_ANNOTATION] = chain?.logo ?? null;
    row._chain_code = chain?.code ?? null;
    row._chain_name = chain?.name ?? null;
    row._chain_network = chain?.network ?? null;
    // The network's own coin: a fee is paid in it, whatever asset the row moved.
    row._native_symbol = chain?.symbol ?? null;
    row[EXPLORER_TX_ANNOTATION] = explorerTxUrl(chain?.explorer, row.tx_hash);
  }
}
