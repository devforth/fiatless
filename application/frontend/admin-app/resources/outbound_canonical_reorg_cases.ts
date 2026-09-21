import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "outbound_canonical_reorg_cases",
  resourceId: "outbound_canonical_reorg_cases",
  label: "Reorg Cases",
  recordLabel: (r) => `Reorg case ${String(r.id).slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Case", columns: ["blockchain_id", "withdrawal_id", "status", "reason_code", "detected_at"] },
      { groupName: "Former chain proof", columns: ["tx_hash", "former_inclusion_position", "former_inclusion_block_hash"] },
      { groupName: "Prior ledger state", columns: ["former_withdrawal_status", "former_transaction_state"] },
      { groupName: "Case timeline", columns: ["reappeared_at", "operator_attention_at", "resolved_at", "audit_event_id"] },
      { groupName: "Record details", columns: ["id", "created_at", "updated_at"] },
    ],
    // An exception queue, ordered by when the reorg was seen.
    defaultSort: { columnName: "detected_at", direction: "desc" },
  },
  columns: [
    {
      name: "id",
      label: "Case ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
    },
    {
      // "Bitcoin (SIGNET)", the way the same field reads everywhere else. On
      // an exception queue, which chain is the first thing asked.
      name: "blockchain_id",
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      // A link to the payout the case is about, rather than a uuid that ends
      // in a copy-paste into the Withdrawals filter.
      name: "withdrawal_id",
      label: "Payout",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "withdrawals" },
    },
    {
      name: "status",
      label: "Case status",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "open", label: "Watching" },
        { value: "reappeared", label: "Reappeared on chain" },
        { value: "operator_attention", label: "Needs an operator" },
        { value: "resolved", label: "Resolved" },
      ],
    },
    {
      name: "reason_code",
      label: "Reorg reason code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "tx_hash",
      label: "Transaction hash",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_withdrawal_status",
      label: "Payout status before reorg",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_transaction_state",
      label: "Transaction state before reorg",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_inclusion_position",
      label: "Previous inclusion position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "former_inclusion_block_hash",
      label: "Previous inclusion block hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "detected_at",
      label: "Reorg detected",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "reappeared_at",
      label: "Transaction reappeared",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "operator_attention_at",
      label: "Operator attention requested",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "resolved_at",
      label: "Case resolved",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "audit_event_id",
      label: "Detection audit event ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      label: "Record created",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "updated_at",
      label: "Last updated",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
