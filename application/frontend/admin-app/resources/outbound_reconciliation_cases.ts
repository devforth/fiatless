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
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "project_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "withdrawal_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "reason_code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_reason_code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attention_requested_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "attempt_count",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_safe_error_code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "last_error_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "safe_context",
      type: AdminForthDataTypes.JSON,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "resolution_code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "resolution_actor_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "resolved_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
