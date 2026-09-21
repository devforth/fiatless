import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AfterDataSourceResponseFunction } from "adminforth";
import { CHAIN_LOGO_ANNOTATION, EXPLORER_TX_ANNOTATION, foreignKeyOf } from "../custom/addressDisplay.js";
import { explorerTxUrl } from "../custom/explorerLink.js";
import { sensitiveColumn } from "../permissions.js";

/**
 * Gives each payout its chain identity, asset symbol and explorer URL.
 *
 * Same two catalog reads the Transactions list makes (resources/
 * wallet_transactions.ts), and for the same reason: the spelling each explorer
 * wants differs per family, so one place decides it. Two reads for the whole
 * page, not one per row. Symbols come from the balance view the console role
 * may read; no direct grant on chain_assets is required.
 *
 * A failure leaves the annotation unset, and TransactionHash.vue then renders
 * the hash as plain monospace text with the full value on the tooltip. A hash
 * is worth reading even when it is not worth clicking, and a broken link on a
 * payout screen is worse than none.
 */
const linkExplorers: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };
  try {
    const [networks, families, assets] = await Promise.all([
      adminforth.resource("blockchains").list([], 1000, 0, [], ["id", "chain_id", "name", "network", "explorer_url"]),
      adminforth.resource("chains").list([], 1000, 0, [], ["id", "code", "logo_url"]),
      adminforth.resource("withdrawals").dataConnector.client.query(
        `SELECT DISTINCT chain_asset_id AS id, symbol FROM public.wallet_asset_balances
         WHERE chain_asset_id = ANY($1::uuid[])`,
        [[...new Set(rows.map((row) => row.chain_asset_id).filter((id) => typeof id === "string"))]],
      ),
    ]);
    const codeByFamily = new Map<string, { code: unknown; logo: unknown }>();
    for (const family of families) {
      if (typeof family?.id === "string") codeByFamily.set(family.id, { code: family.code, logo: family.logo_url });
    }
    const symbolByAsset = new Map<string, string>(assets.rows.map((asset: { id: string; symbol: string }) => [asset.id, asset.symbol]));
    const byNetwork = new Map<string, { code: unknown; logo: unknown; name: unknown; network: unknown; explorer: unknown }>();
    for (const network of networks) {
      if (typeof network?.id !== "string") continue;
      byNetwork.set(network.id, {
        code: typeof network.chain_id === "string" ? codeByFamily.get(network.chain_id)?.code : null,
        logo: typeof network.chain_id === "string" ? codeByFamily.get(network.chain_id)?.logo : null,
        name: network.name,
        network: network.network,
        explorer: network.explorer_url ?? null,
      });
    }
    for (const row of rows) {
      // Not row.blockchain_id: it declares a foreignResource, so AdminForth
      // has already rewritten it to { label, pk } by the time this runs.
      const blockchainId = foreignKeyOf(row, "blockchain_id");
      const chain = blockchainId ? byNetwork.get(blockchainId) : undefined;
      row[EXPLORER_TX_ANNOTATION] = explorerTxUrl(chain?.explorer, row.tx_hash, chain?.code);
      row[CHAIN_LOGO_ANNOTATION] = chain?.logo ?? null;
      row._chain_name = chain?.name ?? null;
      row._chain_network = chain?.network ?? null;
      row._asset_symbol = symbolByAsset.get(String(row.chain_asset_id)) ?? null;
    }
  } catch (error: unknown) {
    // The message can name columns and roles; the operator gets plain hashes,
    // the log gets the cause.
    console.error(
      `withdrawal explorer links unavailable: ${error instanceof Error ? error.message : String(error)}`,
    );
  }
  return { ok: true };
};

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "withdrawals",
  resourceId: "withdrawals",
  label: "Withdrawals",
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    // Queueing a withdrawal is a console route with its own audit row, not a
    // resource create: custom/NewWithdrawal.vue posts to /admin/api/withdrawals.
    pageInjections: { list: {
      beforeActionButtons: "@@/NewWithdrawal.vue",
      afterBreadcrumbs: "@@/WithdrawalsAttention.vue",
    } },
    // A payout queue read backwards from now. Without this the six rows on a
    // local install arrived in no order at all and the newest payout was the
    // third row down.
    defaultSort: { columnName: "created_at", direction: "desc" },
  },
  hooks: {
    list: { afterDatasourceResponse: linkExplorers },
    show: { afterDatasourceResponse: linkExplorers },
  },
  columns: [
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "id",
      label: "Payout",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/WithdrawalValue.vue" },
      showIn: { show: true, list: true, filter: true },
    },
    {
      // "Bitcoin (SIGNET)" rather than a uuid, the way the same field already
      // reads on Transactions and Canonical Transactions. Also what lets the
      // hook above find the row's explorer.
      name: "blockchain_id",
      label: "Chain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      components: { list: "@@/LedgerChain.vue" },
    },
    {
      name: "chain_asset_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // The payout lifecycle is separate from chain transaction confirmation.
      // Keep the seven database values available as a dropdown filter.
      name: "status",
      type: AdminForthDataTypes.STRING,
      // The list separates status, chain proof and failure explanation so
      // they can be scanned independently. The record keeps the full context.
      components: {
        list: "@@/WithdrawalState.vue",
        show: { file: "@@/WithdrawalState.vue", meta: { detailed: true } },
      },
      enum: [
        { value: "queued", label: "Queued" },
        { value: "signing", label: "Signing" },
        { value: "broadcast", label: "Broadcast" },
        { value: "confirming", label: "Confirming" },
        { value: "confirmed", label: "Confirmed" },
        { value: "failed", label: "Failed" },
        { value: "cancelled", label: "Cancelled" },
      ],
    },
    {
      // STRING, never DECIMAL: ValueRenderer.vue puts a decimal column through
      // parseFloat (line 104), and no amount on this console is ever a
      // JavaScript float -- the same reason wallet_transactions.ts declares its
      // amount a string. Declared DECIMAL, a payout of
      // 0.000000000000000001 ETH renders as 1e-18.
      name: "amount",
      type: AdminForthDataTypes.STRING,
      // Right-aligned tabular mono. Left-aligned proportional amounts in a
      // payout queue cannot be compared by eye, which is the one thing the
      // column is read for.
      components: {
        list: "@@/WithdrawalValue.vue",
        show: "@@/WithdrawalValue.vue",
      },
    },
    {
      // Named for what it is. "Raw Amount" beside "Amount", both reading "12",
      // explained neither.
      name: "raw_amount",
      label: "Base units (as broadcast)",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "source",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    ...["destination_type", "fee_policy", "requested_by"].map((name) => ({
      name, type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    })),
    {
      name: "destination_address",
      label: "Destination",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/WithdrawalValue.vue" },
      // Shortened without guessing ownership; the server still withholds it
      // unless the role holds field:withdrawals.destination_address.
      ...sensitiveColumn("withdrawals", "destination_address"),
    },
    {
      name: "destination_tag",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("withdrawals", "destination_tag", { list: false, filter: false }),
    },
    {
      name: "destination_memo",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("withdrawals", "destination_memo", { list: false, filter: false }),
    },
    {
      // Short, monospace, and a link out to the chain's own explorer, the way
      // the Transactions list already renders a hash. It was 66 proportional
      // characters of the same grey as every other cell: the one column that
      // answers "did this land on chain?" and it took a copy-paste to use.
      name: "tx_hash",
      label: "Chain proof",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/WithdrawalValue.vue" },
    },
    {
      name: "attempt_count",
      type: AdminForthDataTypes.STRING,
      label: "Tries",
      // A bare "10" says nothing; the ceiling is per withdrawal and lives in
      // the next column, which the list did not carry.
      components: {
        list: "@@/WithdrawalAttempts.vue",
        show: "@@/WithdrawalAttempts.vue",
      },
    },
    {
      name: "max_attempts",
      type: AdminForthDataTypes.STRING,
      // In the list PAYLOAD but not as a column of its own: the Tries cell
      // renders "3 / 10" from both, and a second column holding the constant
      // 10 on every row would be furniture.
      showIn: { show: false, list: false, filter: false },
    },
    {
      name: "failure_code",
      label: "Why it is stuck",
      type: AdminForthDataTypes.STRING,
      // Human explanation in the cell, raw code in the filter so a class of
      // failures remains searchable.
      components: { list: "@@/WithdrawalValue.vue" },
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "failure_message",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_error",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    ...["last_attempt_at", "next_attempt_at", "last_error_at"].map((name) => ({
      name, type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    })),
    {
      name: "lease_owner",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "lease_expires_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "broadcast_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "completed_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
