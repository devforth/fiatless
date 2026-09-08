import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "chain_sync_checkpoints",
  resourceId: "chain_sync_checkpoints",
  label: "Chain Sync Checkpoints",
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
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "stream",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "halted_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "halt_reason",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "last_error",
      type: AdminForthDataTypes.TEXT,
    },
    {
      name: "scanner_stale",
      type: AdminForthDataTypes.BOOLEAN,
    },
    {
      name: "scanner_lag",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "next_position",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "observed_position",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "safe_position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "finalized_position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_successful_scan_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "node_heads_observed_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "allowlist_revision",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "version",
      type: AdminForthDataTypes.STRING,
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
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
