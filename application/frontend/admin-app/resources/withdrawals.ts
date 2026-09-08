import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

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
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "project_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "chain_asset_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "amount",
      type: AdminForthDataTypes.DECIMAL,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "raw_amount",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "source",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "destination_address",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "destination_tag",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "destination_memo",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "tx_hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "attempt_count",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "max_attempts",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "failure_code",
      type: AdminForthDataTypes.STRING,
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
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
