import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AfterDataSourceResponseFunction } from "adminforth";
import { CHAIN_LOGO_ANNOTATION, EXPLORER_TX_ANNOTATION, foreignKeyOf } from "../custom/addressDisplay.js";
import { explorerTxUrl } from "../custom/explorerLink.js";
import { sensitiveColumn } from "../permissions.js";

// Symbols come from the balance view: the console role has no grant on chain_assets.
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
      // AdminForth has already rewritten this foreignResource column to { label, pk } here.
      const blockchainId = foreignKeyOf(row, "blockchain_id");
      const chain = blockchainId ? byNetwork.get(blockchainId) : undefined;
      row[EXPLORER_TX_ANNOTATION] = explorerTxUrl(chain?.explorer, row.tx_hash, chain?.code);
      row[CHAIN_LOGO_ANNOTATION] = chain?.logo ?? null;
      row._chain_name = chain?.name ?? null;
      row._chain_network = chain?.network ?? null;
      row._asset_symbol = symbolByAsset.get(String(row.chain_asset_id)) ?? null;
    }
  } catch (error: unknown) {
    // DB errors can name columns and roles: log the cause; the operator just gets plain hashes.
    console.error(
      `withdrawal explorer links unavailable: ${error instanceof Error ? error.message : String(error)}`,
    );
  }
  return { ok: true };
};

// The console's DB role may only SELECT withdrawals; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "withdrawals",
  resourceId: "withdrawals",
  label: "Withdrawals",
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    // Withdrawals are queued through NewWithdrawal.vue's audited route, never a resource create.
    pageInjections: { list: {
      beforeActionButtons: "@@/NewWithdrawal.vue",
      afterBreadcrumbs: "@@/WithdrawalsAttention.vue",
    } },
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
      name: "status",
      type: AdminForthDataTypes.STRING,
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
      // STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals, so 1 wei would read 1e-18.
      name: "amount",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/WithdrawalValue.vue",
        show: "@@/WithdrawalValue.vue",
      },
    },
    {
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
      name: "tx_hash",
      label: "Chain proof",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/WithdrawalValue.vue" },
    },
    {
      name: "attempt_count",
      type: AdminForthDataTypes.STRING,
      label: "Tries",
      components: {
        list: "@@/WithdrawalAttempts.vue",
        show: "@@/WithdrawalAttempts.vue",
      },
    },
    {
      name: "max_attempts",
      type: AdminForthDataTypes.STRING,
      // Hidden but still fetched: the Tries cell renders "3 / 10" from it.
      showIn: { show: false, list: false, filter: false },
    },
    {
      name: "failure_code",
      label: "Why it is stuck",
      type: AdminForthDataTypes.STRING,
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
