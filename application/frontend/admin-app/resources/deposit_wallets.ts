import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "deposit_wallets",
  resourceId: "deposit_wallets",
  label: "Deposit Wallets",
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
      name: "wallet_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "external_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "address",
      type: AdminForthDataTypes.STRING,
      // A deposit address links one customer to everything they have ever
      // sent.
      ...sensitiveColumn("deposit_wallets", "address"),
    },
    {
      name: "requested_address_type",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "actual_address_type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "routing_tag",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "history_sync_status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "history_sync_failure_code",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "history_sync_failure_message",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "history_sync_completed_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "attempt_count",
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
      name: "completed_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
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
