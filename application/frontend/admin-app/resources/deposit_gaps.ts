import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

import type { DeploymentMode } from "../custom/deploymentMode.js";
import { actorColumn } from "../permissions.js";

// public.deposit_gaps: a customer address read on chain against the ledger. Read only; the credit is an audited door.
const showOnly = { show: true, list: false, filter: false };
// STRING, never DECIMAL: AdminForth's ValueRenderer parseFloats decimals.
const amount = (name: string, label: string, list = true) =>
  ({ name, label, type: AdminForthDataTypes.STRING, showIn: { show: true, list, filter: false } });

export default (mode: DeploymentMode): AdminForthResourceInput => ({
  dataSource: "maindb",
  table: "deposit_gaps",
  resourceId: "deposit_gaps",
  label: "Deposit gaps",
  recordLabel: (r) => `${r.kind === "deposit_gap" ? "Deposit gap" : "Ledger above chain"} · ${r.customer}`,
  options: {
    allowedActions: { create: false, edit: false, delete: false },
    defaultSort: { columnName: "detected_at", direction: "desc" },
    pageInjections: { show: { bottom: [{ file: "@@/CreditDepositGap.vue", meta: { mode } }] } },
    showFieldGroups: [
      { groupName: "Gap", columns: ["kind", "status", "customer", "blockchain_id", "symbol", "delta"] },
      { groupName: "Read on chain", columns: ["chain_balance", "ledger_balance", "position", "block_hash", "last_seen_at"] },
      { groupName: "Credit", columns: ["credited_by", "credit_reason", "credit_tx_hash", "closed_at"] },
      { groupName: "Identifiers", columns: ["id", "deposit_wallet_id", "chain_asset_id", "posting_id", "audit_event_id", "detected_at"] },
    ],
  },
  columns: [
    { name: "id", label: "Incident ID", primaryKey: true, type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "detected_at", label: "Detected", type: AdminForthDataTypes.DATETIME },
    {
      name: "kind",
      label: "Kind",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "deposit_gap", label: "The chain holds more" },
        { value: "ledger_above_chain", label: "The ledger counts more" },
      ],
    },
    {
      name: "status",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "open", label: "Open" },
        { value: "credited", label: "Credited" },
        { value: "resolved", label: "Resolved" },
        // A credit reversed because a chain effect posted the same movement (migration 158): closed.
        { value: "superseded", label: "Closed" },
      ],
    },
    { name: "customer", label: "Customer", type: AdminForthDataTypes.STRING },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    { name: "symbol", label: "Asset", type: AdminForthDataTypes.STRING },
    amount("delta", "Chain less ledger"),
    amount("chain_balance", "On chain", false),
    amount("ledger_balance", "In the ledger", false),
    { name: "position", label: "Read at block", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "block_hash", label: "Block hash", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "last_seen_at", label: "Last compared", type: AdminForthDataTypes.DATETIME, showIn: showOnly },
    { name: "closed_at", label: "Closed", type: AdminForthDataTypes.DATETIME },
    { name: "credited_by", label: "Credited by", type: AdminForthDataTypes.STRING, ...actorColumn() },
    { name: "credit_reason", label: "Reason", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "credit_tx_hash", label: "Transaction", type: AdminForthDataTypes.STRING, showIn: showOnly },
    {
      name: "deposit_wallet_id",
      label: "Customer address",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "deposit_wallets" },
      showIn: showOnly,
    },
    { name: "chain_asset_id", label: "Asset ID", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "posting_id", label: "Posting", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "audit_event_id", label: "Audit event", type: AdminForthDataTypes.STRING, showIn: showOnly },
  ],
});
