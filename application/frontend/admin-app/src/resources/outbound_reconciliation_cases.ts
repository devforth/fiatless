import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

import { actorColumn } from "../permissions.js";
import { annotateMoveKinds } from "./withdrawals.js";

// The console's DB role may only SELECT this table; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "outbound_reconciliation_cases",
  resourceId: "outbound_reconciliation_cases",
  label: "Reconciliation",
  recordLabel: (r) => `Reconciliation case ${String(r.id).slice(0, 8)}`,
  hooks: {
    list: { afterDatasourceResponse: annotateMoveKinds },
    show: { afterDatasourceResponse: annotateMoveKinds },
  },
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Case", columns: ["withdrawal_id", "blockchain_id", "status", "reason_code", "created_at"] },
      { groupName: "Attention", columns: ["attention_reason_code", "attention_requested_at"] },
      { groupName: "Retries", columns: ["attempt_count", "last_safe_error_code", "last_error_at", "safe_context"] },
      { groupName: "Resolution", columns: ["resolution_code", "resolution_actor_id", "resolved_at"] },
      { groupName: "Identifiers", columns: ["id", "updated_at"] },
    ],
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
        { value: "pending", label: "Open" },
        { value: "running", label: "Checking" },
        { value: "retry", label: "Retrying" },
        { value: "operator_attention", label: "Needs an operator" },
        { value: "resolved", label: "Resolved" },
        { value: "cancelled", label: "Cancelled" },
      ],
    },
    {
      name: "reason_code",
      label: "Reason",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_reason_code",
      label: "Attention reason",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_requested_at",
      label: "Escalated",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "attempt_count",
      label: "Attempts",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_safe_error_code",
      label: "Last error",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "last_error_at",
      label: "Last error at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "safe_context",
      label: "Context",
      type: AdminForthDataTypes.JSON,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "resolution_code",
      label: "Resolution",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "resolution_actor_id",
      label: "Resolved by",
      type: AdminForthDataTypes.STRING,
      ...actorColumn(),
    },
    {
      name: "resolved_at",
      label: "Resolved",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "created_at",
      label: "Opened",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "updated_at",
      label: "Updated",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
