import { AdminForthDataTypes, AdminForthFilterOperators } from "adminforth";
import type {
  AdminForthResourceInput,
  AfterDataSourceResponseFunction,
  BeforeDataSourceRequestFunction,
} from "adminforth";

import { isUuid } from "../api/fiatless.js";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { sensitiveColumn } from "../permissions.js";
import { annotateNetworks, filterByNetworkMode } from "./networkFence.js";

// public.customer_payments: money a customer sent to their deposit address. Read-only for the console's DB role.

// A payment's id is wallet:asset:transaction. Its asset and transaction named too, the view reads that one pending
// payment by key instead of every pending payment of the network.
export const narrowToPayment: BeforeDataSourceRequestFunction = async ({ query }) => {
  const filters: Array<{ field?: unknown; operator?: unknown; value?: unknown }> = Array.isArray(query?.filters)
    ? query.filters
    : [];
  const id = filters.find((filter) => filter?.field === "id" && filter?.operator === AdminForthFilterOperators.EQ);
  const parts = typeof id?.value === "string" ? id.value.split(":") : [];
  if (parts.length === 3 && parts.every(isUuid)) {
    filters.push(
      { field: "chain_asset_id", operator: AdminForthFilterOperators.EQ, value: parts[1] },
      { field: "chain_transaction_id", operator: AdminForthFilterOperators.EQ, value: parts[2] },
    );
  }
  return { ok: true };
};

const annotate: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  try {
    await annotateNetworks(rows, adminforth);
  } catch (error: unknown) {
    // The rows still render; only the chain name, logo and explorer link are missing.
    console.error(`payment network lookup failed: ${error instanceof Error ? error.message : String(error)}`);
  }
  return { ok: true };
};

const showOnly = { show: true, list: false, filter: false };

export default (mode: AdminRuntimeMode): AdminForthResourceInput => ({
  dataSource: "maindb",
  table: "customer_payments",
  resourceId: "payments",
  label: "Payments",
  recordLabel: (r) => `Payment from ${r.customer}`,
  options: {
    allowedActions: { create: false, edit: false, delete: false },
    defaultSort: { columnName: "event_time", direction: "desc" },
    pageInjections: { list: { afterBreadcrumbs: { file: "@@/LiveList.vue", meta: { topics: ["transactions"] } } } },
  },
  hooks: {
    list: {
      beforeDatasourceRequest: filterByNetworkMode(mode, "Payments are unavailable"),
      afterDatasourceResponse: annotate,
    },
    show: {
      beforeDatasourceRequest: [filterByNetworkMode(mode, "Payments are unavailable"), narrowToPayment],
      afterDatasourceResponse: annotate,
    },
  },
  columns: [
    {
      name: "id",
      label: "Payment ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: showOnly,
    },
    { name: "event_time", label: "Time", type: AdminForthDataTypes.DATETIME },
    { name: "customer", label: "Customer", type: AdminForthDataTypes.STRING },
    {
      // STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals.
      name: "amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      components: { list: "@@/WalletAmount.vue" },
      showIn: { show: true, list: true, filter: false },
    },
    {
      name: "symbol",
      label: "Asset",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      components: { list: "@@/LedgerChain.vue" },
    },
    {
      name: "state",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      // No "reverted": a reverted transaction moves 0, and customer_payments lists amounts above 0 only.
      enum: [
        { value: "detected", label: "Pending" },
        { value: "confirming", label: "Confirming" },
        { value: "confirmed", label: "Confirmed" },
      ],
      components: { list: "@@/TransactionConfirmation.vue", show: "@@/TransactionState.vue" },
    },
    {
      name: "sender_address",
      label: "From",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("payments", "sender_address", { list: false, filter: false }),
    },
    {
      name: "deposit_address",
      label: "To",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("payments", "deposit_address", { list: false, filter: false }),
    },
    { name: "tx_hash", label: "Transaction", type: AdminForthDataTypes.STRING, showIn: showOnly },
    // The status cell reads the progress columns from the row, so a list request must fetch them.
    { name: "current_confirmation_count", label: "Confirmations", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "required_confirmation_count", label: "Required", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "remaining_confirmation_count", label: "Remaining", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "progress_percent", label: "Progress", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "confirmation_mode", label: "Confirmation mode", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "current_phase", label: "Current phase", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "target_phase", label: "Target phase", type: AdminForthDataTypes.STRING, showIn: showOnly },
    {
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
      showIn: showOnly,
    },
    { name: "block_position", label: "Block", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "confirmed_at", label: "Confirmed", type: AdminForthDataTypes.DATETIME, showIn: showOnly },
    // Plain strings, not foreign resources: a foreign dropdown would list another resource's rows to a merchant.
    {
      name: "deposit_wallet_id",
      label: "Deposit address ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    { name: "chain_asset_id", label: "Asset ID", type: AdminForthDataTypes.STRING, showIn: { show: true, list: false, filter: true } },
    { name: "chain_transaction_id", label: "On-chain record ID", type: AdminForthDataTypes.STRING, showIn: showOnly },
  ],
});
