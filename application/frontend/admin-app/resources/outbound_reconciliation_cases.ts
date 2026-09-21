import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "outbound_reconciliation_cases",
  resourceId: "outbound_reconciliation_cases",
  label: "Reconciliation Cases",
  recordLabel: (r) => `Reconciliation case ${String(r.id).slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Case", columns: ["blockchain_id", "withdrawal_id", "status", "reason_code", "created_at"] },
      { groupName: "Operator attention", columns: ["attention_reason_code", "attention_requested_at"] },
      { groupName: "Retry evidence", columns: ["attempt_count", "last_safe_error_code", "last_error_at", "safe_context"] },
      { groupName: "Resolution", columns: ["resolution_code", "resolution_actor_id", "resolved_at"] },
      { groupName: "Record details", columns: ["id", "updated_at"] },
    ],
    // An exception queue: newest case first.
    defaultSort: { columnName: "created_at", direction: "desc" },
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
        { value: "pending", label: "Pending" },
        { value: "running", label: "Running" },
        { value: "retry", label: "Awaiting retry" },
        { value: "operator_attention", label: "Needs an operator" },
        { value: "resolved", label: "Resolved" },
        { value: "cancelled", label: "Cancelled" },
      ],
    },
    {
      name: "reason_code",
      label: "Case reason code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_reason_code",
      label: "Attention reason code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_requested_at",
      label: "Attention requested",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "attempt_count",
      label: "Attempts made",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_safe_error_code",
      label: "Latest safe error code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "last_error_at",
      label: "Latest error recorded",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "safe_context",
      label: "Recorded safe context",
      type: AdminForthDataTypes.JSON,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "resolution_code",
      label: "Resolution code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "resolution_actor_id",
      label: "Resolved by",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "resolved_at",
      label: "Resolved",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "created_at",
      label: "Case opened",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "updated_at",
      label: "Last updated",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
