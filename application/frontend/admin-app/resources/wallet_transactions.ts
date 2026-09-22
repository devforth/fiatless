import { AdminForthDataTypes, AdminForthFilterOperators } from "adminforth";
import type {
  AdminForthResourceInput,
  AfterDataSourceResponseFunction,
  BeforeDataSourceRequestFunction,
} from "adminforth";

import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import {
  ADDRESSES_UNRESOLVED,
  ADDRESS_ANNOTATIONS,
  CHAIN_LOGO_ANNOTATION,
  EXPLORER_TX_ANNOTATION,
  foreignKeyOf,
  shortAddress,
} from "../custom/addressDisplay.js";
import { explorerTxUrl } from "../custom/explorerLink.js";
import {
  NETWORK_MODE_ENUM,
  NETWORK_MODE_FIELD,
  modeBlockchainFilterValue,
  requestedNetworkMode,
} from "../custom/networkMode.js";
import { sensitiveColumn } from "../permissions.js";

// public.wallet_transactions is read-only for the console's DB role; the action flags below are only UI.

// network_mode is virtual: it becomes blockchain_id IN (...). Also on show, so another network's row is not reachable by URL.
// Fails closed: if the catalog cannot be read, refuse rather than show every network.
function filterByNetworkMode(defaultMode: AdminRuntimeMode): BeforeDataSourceRequestFunction {
  return async ({ query, filtersTools, adminforth }) => {
    const mode = requestedNetworkMode(query?.filters, defaultMode);
    filtersTools.removeTopFilterIfExists(NETWORK_MODE_FIELD);
    let rows: Array<{ id?: unknown; network?: unknown }>;
    try {
      rows = await adminforth.resource("blockchains").list([], 1000, 0, undefined, ["id", "network"]);
    } catch (error: unknown) {
      // DB errors can name columns and roles: log the cause, show the operator a state.
      console.error(
        `network mode fence could not read blockchains: ${error instanceof Error ? error.message : String(error)}`,
      );
      return { ok: false, error: "Transactions are unavailable" };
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

// Case-folded: EVM addresses appear both EIP-55 and lowercase; base58 checksums make folding safe elsewhere.
// On failure rows are marked unresolved, not bare: bare would show our own treasury as an external party.
const addressColumns = ["sender_address", "recipient_address"] as const;

const markOurAddresses: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };

  const probes = new Set<string>();
  for (const row of rows) {
    for (const column of addressColumns) {
      const value = row[column];
      if (typeof value === "string" && value.length > 0) {
        probes.add(value);
        probes.add(value.toLowerCase());
      }
    }
  }
  if (probes.size === 0) return { ok: true };

  try {
    const ours = await adminforth
      .resource("wallets")
      .list([{ field: "address", operator: AdminForthFilterOperators.IN, value: [...probes] }],
        probes.size, 0, [], ["id", "address"]);
    const walletByAddress = new Map<string, string>();
    for (const wallet of ours) {
      if (typeof wallet?.address === "string" && typeof wallet?.id === "string") {
        walletByAddress.set(wallet.address.toLowerCase(), wallet.id);
      }
    }
    for (const row of rows) {
      for (const column of addressColumns) {
        const value = row[column];
        const owner = typeof value === "string" ? walletByAddress.get(value.toLowerCase()) : undefined;
        row[ADDRESS_ANNOTATIONS[column]] = owner ?? null;
      }
    }
    const [networks, families] = await Promise.all([
      adminforth.resource("blockchains").list([], 1000, 0, [], ["id", "chain_id", "name", "network", "explorer_url"]),
      adminforth.resource("chains").list([], 1000, 0, [], ["id", "code", "logo_url"]),
    ]);
    const familyById = new Map<string, { code: unknown; logo: unknown }>();
    for (const family of families) {
      if (typeof family?.id === "string") {
        familyById.set(family.id, { code: family.code, logo: family.logo_url });
      }
    }
    const byNetwork = new Map<string, { logo: unknown; code: unknown; name: unknown; network: unknown; explorer: unknown }>();
    for (const network of networks) {
      if (typeof network?.id !== "string") continue;
      const family = typeof network.chain_id === "string" ? familyById.get(network.chain_id) : undefined;
      byNetwork.set(network.id, {
        logo: family?.logo ?? null,
        code: family?.code ?? null,
        name: network.name,
        network: network.network,
        explorer: network.explorer_url ?? null,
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
      row[EXPLORER_TX_ANNOTATION] = explorerTxUrl(chain?.explorer, row.tx_hash, chain?.code);
    }
  } catch (error: unknown) {
    console.error(
      `address ownership lookup failed: ${error instanceof Error ? error.message : String(error)}`,
    );
    for (const row of rows) {
      row[ADDRESSES_UNRESOLVED] = true;
    }
  }
  return { ok: true };
};

export default (mode: AdminRuntimeMode): AdminForthResourceInput => ({
  dataSource: "maindb",
  table: "wallet_transactions",
  resourceId: "wallet_transactions",
  label: "Transactions",
  recordLabel: (r) => `Transaction ${shortAddress(r.tx_hash || r.id)}`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // event_time is block time, so this is chain order.
    defaultSort: { columnName: "event_time", direction: "desc" },
    pageInjections: { show: { afterBreadcrumbs: ["@@/BitcoinTransactionFlow.vue"] } },
    showFieldGroups: [
      { groupName: "Wallet movement", columns: ["event_time", "blockchain_id", "wallet_amount", "symbol", "sender_address", "recipient_address"] },
      { groupName: "Confirmation", columns: ["state", "current_confirmation_count", "required_confirmation_count", "confirmation_mode", "current_phase", "target_phase", "scanner_stale", "confirmed_at"] },
      { groupName: "Chain record", columns: ["tx_hash", "block_position", "fee", "chain_transaction_id"] },
      { groupName: "Record identifiers", columns: ["id", "wallet_id", "chain_asset_id"] },
    ],
  },
  hooks: {
    list: {
      beforeDatasourceRequest: filterByNetworkMode(mode),
      afterDatasourceResponse: markOurAddresses,
    },
    show: { beforeDatasourceRequest: filterByNetworkMode(mode) },
  },
  columns: [
    {
      name: "id",
      label: "Movement ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "event_time",
      label: "Time",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "blockchain_id",
      label: "Chain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      components: { list: "@@/LedgerChain.vue" },
    },
    {
      // STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals, and no amount here is ever a float.
      name: "wallet_amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/WalletAmount.vue",
      },
      showIn: { show: true, list: true, filter: false },
    },
    {
      name: "symbol",
      label: "Asset",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "counterparty",
      label: "Counterparty",
      virtual: true,
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/TransactionCounterparty.vue" },
      showIn: { list: true, show: false, filter: false, create: false, edit: false },
    },
    {
      name: "tx_hash",
      label: "Transaction",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/TransactionHash.vue" },
    },
    {
      name: "state",
      label: "Confirmation",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/TransactionConfirmation.vue",
        show: "@@/TransactionState.vue",
      },
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      components: {
        show: "@@/ConfirmationProgress.vue",
      },
      showIn: { show: true, list: false, filter: false },
    },
    {
      // Declared for ConfirmationProgress.vue: AdminForth fetches every declared column for a list, whatever showIn says.
      name: "required_confirmation_count",
      label: "Required Confirmations",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: NETWORK_MODE_FIELD,
      label: "Network",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      enum: [...NETWORK_MODE_ENUM],
      showIn: { filter: true, list: false, show: false, create: false, edit: false },
    },
    {
      // Also read by the confirmation cell to pick its branch.
      name: "confirmation_mode",
      label: "Confirmation Mode",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      // Phase-based chains (EVM, Solana, XRPL) show progress from these; the badge needs them on the row.
      name: "current_phase",
      label: "Current Phase",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "target_phase",
      label: "Target Phase",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "sender_address",
      label: "From",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/TransactionAddress.vue", show: "@@/TransactionParty.vue" },
      ...sensitiveColumn("wallet_transactions", "sender_address", { list: false }),
    },
    {
      name: "recipient_address",
      label: "To",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/TransactionAddress.vue", show: "@@/TransactionParty.vue" },
      ...sensitiveColumn("wallet_transactions", "recipient_address", { list: false }),
    },
    {
      name: "fee",
      label: "Network fee",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "confirmed_at",
      label: "Confirmed At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "block_position",
      label: "Block",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // Plain strings, not foreign resources: the wallet screen's link filters on the raw uuid.
      name: "wallet_id",
      label: "Wallet ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "chain_asset_id",
      label: "Chain asset ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "chain_transaction_id",
      label: "Canonical Transaction",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "chain_transactions" },
      showIn: { show: true, list: false, filter: true },
    },
  ],
});
