import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";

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
    pageInjections: { list: { beforeActionButtons: "@@/NewWithdrawal.vue" } },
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
      name: "chain_asset_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "amount",
      type: AdminForthDataTypes.DECIMAL,
    },
    {
      name: "raw_amount",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "source",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "destination_address",
      type: AdminForthDataTypes.STRING,
      // Where a customer's money goes: withheld unless the role holds
      // field:withdrawals.destination_address.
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
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "attempt_count",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "max_attempts",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "failure_code",
      type: AdminForthDataTypes.STRING,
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
