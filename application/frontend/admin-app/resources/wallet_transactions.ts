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

// One row per wallet, asset and transaction, straight from
// public.wallet_transactions. Read-only: fiatless_admin holds SELECT on the
// view and nothing else, so the flags below are a UI courtesy and the database
// is what enforces it.
//
// This is the console's Transactions screen. It carries the same set of
// transactions as chain_transactions -- one row there, one row here per wallet
// and asset that the transaction moved -- with the amount, asset and
// counterparties that screen has no column for. It is reached from the sidebar,
// from a wallet's asset row (which arrives with wallet_id and chain_asset_id
// already filtered, custom/consoleUrl.ts) and from the recent-transaction
// panels on a wallet or blockchain.
//
// Withdrawals appear here as what they are on chain: an outbound movement of
// the main wallet, negative, with the same hash the withdrawal row carries. A
// withdrawal that has not been broadcast has no transaction to show, which is
// what the Withdrawals screen is for.

/**
 * Answers the Network filter, defaulting to the deployment's own network.
 *
 * The operator picks Testnet or Mainnet in the filter panel; the menu link
 * arrives with the deployment's own already selected, so the default is
 * visible rather than silently applied. `network_mode` is a virtual column --
 * no column of the view carries a network -- so this reads the choice, drops
 * the filter before the connector meets a column that does not exist, and
 * re-expresses it as the `blockchain_id IN (...)` the view can answer.
 *
 * Appended rather than replacing what else the operator asked for: AdminForth
 * ANDs the top-level filter array, so a filter for one blockchain still
 * narrows. Registered on both `list` and `show`, which share a dispatch in
 * adminforth/dist/modules/restApi.js, so a row is not reachable by typing its
 * /show/ URL while the list is on the other network.
 *
 * A failure to read the catalog refuses the request. The alternative is to
 * skip the filter, which would show every network at exactly the moment
 * something is already wrong.
 */
function filterByNetworkMode(defaultMode: AdminRuntimeMode): BeforeDataSourceRequestFunction {
  return async ({ query, filtersTools, adminforth }) => {
    const mode = requestedNetworkMode(query?.filters, defaultMode);
    // Off to the connector it would be `Field 'network_mode' not found`.
    filtersTools.removeTopFilterIfExists(NETWORK_MODE_FIELD);
    let rows: Array<{ id?: unknown; network?: unknown }>;
    try {
      // The catalog is twelve rows seeded by db_init.go plus whatever the Add
      // EVM Chain door has staged; the limit is headroom, not a page size.
      rows = await adminforth.resource("blockchains").list([], 1000, 0, undefined, ["id", "network"]);
    } catch (error: unknown) {
      // The message can name columns and roles; the operator gets a state, the
      // log gets the cause. Same split as readWalletBalances in api/fiatless.ts.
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

/**
 * Marks which counterparty addresses on this page are wallets of ours.
 *
 * The view carries no wallet address, so ownership has to be looked up. It is
 * looked up here, over the addresses actually on the page -- at most two per
 * row -- rather than in the browser, which would otherwise need every address
 * this deployment owns in order to answer the same question.
 *
 * Matching folds case. On EVM the same address is written EIP-55 in one place
 * and lower in another (public.wallet_transactions joins the two with its own
 * `lower()` CASE); on the base58 chains a pair of valid addresses differing
 * only by case cannot exist, because the checksum covers the characters. So
 * folding costs nothing there and is required here.
 *
 * A failure marks the rows unresolved rather than leaving them bare: bare
 * would render every address as external, and an operator reading a sweep into
 * our own treasury as a payout to a stranger is the one outcome worth ruling
 * out.
 */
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
    // The chain's logo and its explorer, both per blockchain. Two small
    // catalog reads, not one per row: six families and twelve networks,
    // whatever the page size.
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
      // Not row.blockchain_id directly: it is a foreignResource column, and
      // AdminForth has already rewritten it to { label, pk } by the time this
      // hook runs. See foreignKeyOf.
      const blockchainId = foreignKeyOf(row, "blockchain_id");
      const chain = blockchainId ? byNetwork.get(blockchainId) : undefined;
      row[CHAIN_LOGO_ANNOTATION] = chain?.logo ?? null;
      row._chain_code = chain?.code ?? null;
      row._chain_name = chain?.name ?? null;
      row._chain_network = chain?.network ?? null;
      // Built here rather than in the browser: the spelling each explorer wants
      // differs per family, and one place deciding it is one place to be wrong.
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
    // A wallet history reads backwards from now. `event_time` is the block
    // time, not the row's confirmation stamp, so this really is chain order.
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
      // STRING, never DECIMAL: ValueRenderer.vue puts a decimal column through
      // parseFloat, and no amount on this console is ever a JavaScript float.
      // The cell prints it exactly, signed, with the row's own symbol.
      name: "wallet_amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/WalletAmount.vue",
      },
      showIn: { show: true, list: true, filter: false },
    },
    {
      // The amount cell already prints the symbol; this is here to filter by.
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
      // Short on the list, and a link out to the chain's own explorer. The row
      // click already opens this record's show page, so sending the hash there
      // too would spend the only affordance the column has on a destination
      // the whole row already reaches.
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
      // The filter stays the raw value: the badge is how a state reads, not
      // what it is called in the database.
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
      // Off the list: the state badge carries the count that qualifies it, so
      // "Confirming" and a bare "10 / 25" are one column now. The show page
      // keeps the detailed cell, which has room for the remaining count, the
      // percentage and the stale marker the badge has no space for.
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      components: {
        show: "@@/ConfirmationProgress.vue",
      },
      showIn: { show: true, list: false, filter: false },
    },
    {
      // Read by ConfirmationProgress.vue to build "5 / 19". A list request
      // fetches every declared column regardless of showIn.list
      // (adminforth/dist/modules/restApi.js: selectedDataSourceColumns is
      // undefined when source === 'list'), which is how the same cell works on
      // the chain_transactions list.
      name: "required_confirmation_count",
      label: "Required Confirmations",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      // The network this row's blockchain belongs to. Virtual: the view has no
      // such column, and filterByNetworkMode above turns a choice here into the
      // blockchain ids that qualify. Filter-only -- as a cell it would repeat
      // what the Blockchain column already says on every row.
      name: NETWORK_MODE_FIELD,
      label: "Network",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      enum: [...NETWORK_MODE_ENUM],
      showIn: { filter: true, list: false, show: false, create: false, edit: false },
    },
    {
      // Also read by that cell: it picks the count branch on this value. Named
      // "Confirmation Mode" in full because the filter panel now also carries
      // Network, and two filters called "Mode" is one too many.
      name: "confirmation_mode",
      label: "Confirmation Mode",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      // The other branch. Tron counts confirmations, but EVM finality is a tag
      // (safe, finalized), Solana a commitment and XRPL a validation, and on
      // those chains the progress the state badge shows is a pair of phases
      // rather than a pair of numbers. Declared so the row carries them;
      // without these the badge would read "Phase unavailable" on four of the
      // six families while looking correct on Tron.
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
      // Short and marked on the list, where the column competes for width with
      // five others; the show page keeps the full value, because there the
      // address is the answer rather than a label for one.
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
      // The two columns the wallet screen's link filters on. Plain strings, not
      // foreign resources: the link puts a raw uuid in the query string and the
      // connector has to match it as-is.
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
      // Click through to the canonical record, which carries the confirmation
      // phases, positions and policy this view does not expose.
      name: "chain_transaction_id",
      label: "Canonical Transaction",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "chain_transactions" },
      showIn: { show: true, list: false, filter: true },
    },
  ],
});
