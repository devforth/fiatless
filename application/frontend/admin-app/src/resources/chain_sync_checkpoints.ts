import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The console's DB role may only SELECT this table; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "chain_sync_checkpoints",
  resourceId: "chain_sync_checkpoints",
  label: "Chain Sync",
  recordLabel: (r) => `Checkpoint ${String(r.id).slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Scanner", columns: ["blockchain_id", "stream", "scanner_stale", "last_successful_scan_at"] },
      {
        groupName: "Progress",
        columns: [
          "scanner_lag",
          "next_position",
          "observed_position",
          "safe_position",
          "finalized_position",
          "node_heads_observed_at",
        ],
      },
      { groupName: "Errors", columns: ["halted_at", "halt_reason", "last_error"] },
      { groupName: "Worker", columns: ["allowlist_revision", "version", "lease_owner", "lease_expires_at"] },
      { groupName: "Record", columns: ["id", "updated_at"] },
    ],
    // Fixed order, not stale-first: rows that move have to be re-read.
    defaultSort: { columnName: "stream", direction: "asc" },
  },
  columns: [
    {
      name: "id",
      label: "ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "stream",
      label: "Stream",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "halted_at",
      label: "Halted at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "halt_reason",
      label: "Halt reason",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "last_error",
      label: "Last error",
      type: AdminForthDataTypes.TEXT,
      showIn: { list: false },
    },
    {
      // STRING, not BOOLEAN: AdminForth's boolean cell paints true as a green "Yes", and here true is the failure.
      // The connector still returns true/false (it only coerces declared BOOLEANs), so the enum match holds.
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
    },
    {
      name: "scanner_lag",
      label: "Blocks behind",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "next_position",
      label: "Next block",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "observed_position",
      label: "Chain head",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "safe_position",
      label: "Safe block",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "finalized_position",
      label: "Finalized",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_successful_scan_at",
      label: "Last scan",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "node_heads_observed_at",
      label: "Head observed",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "allowlist_revision",
      label: "Allowlist revision",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "version",
      label: "Version",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "lease_owner",
      label: "Lease owner",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "lease_expires_at",
      label: "Lease expires",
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
