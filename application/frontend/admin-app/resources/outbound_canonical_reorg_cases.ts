import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The console's DB role may only SELECT this table; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "outbound_canonical_reorg_cases",
  resourceId: "outbound_canonical_reorg_cases",
  label: "Reorgs",
  recordLabel: (r) => `Reorg case ${String(r.id).slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Case", columns: ["withdrawal_id", "blockchain_id", "status", "detected_at"] },
      { groupName: "On chain", columns: ["tx_hash", "former_inclusion_position", "former_inclusion_block_hash"] },
      { groupName: "In the ledger", columns: ["former_withdrawal_status", "former_transaction_state"] },
      { groupName: "Timeline", columns: ["reappeared_at", "operator_attention_at", "resolved_at"] },
      { groupName: "Identifiers", columns: ["id", "reason_code", "audit_event_id", "created_at", "updated_at"] },
    ],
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
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "withdrawal_id",
      label: "Payout",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "withdrawals" },
    },
    {
      name: "status",
      label: "Status",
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
      label: "Reason",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "tx_hash",
      label: "Transaction",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_withdrawal_status",
      label: "Payout was",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_transaction_state",
      label: "Transaction was",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_inclusion_position",
      label: "Former block",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "former_inclusion_block_hash",
      label: "Former block hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "detected_at",
      label: "Detected",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "reappeared_at",
      label: "Seen again",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "operator_attention_at",
      label: "Escalated",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "resolved_at",
      label: "Resolved",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "audit_event_id",
      label: "Audit event ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "updated_at",
      label: "Updated",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
