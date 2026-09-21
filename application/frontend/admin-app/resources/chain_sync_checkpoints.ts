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
  recordLabel: (r) => `Checkpoint ${String(r.id).slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Scanner", columns: ["blockchain_id", "stream", "scanner_stale", "last_successful_scan_at"] },
      { groupName: "Chain progress", columns: ["scanner_lag", "next_position", "observed_position", "safe_position", "finalized_position", "node_heads_observed_at"] },
      { groupName: "Halt and error", columns: ["halted_at", "halt_reason", "last_error"] },
      { groupName: "Worker and configuration", columns: ["allowlist_revision", "version", "lease_owner", "lease_expires_at"] },
      { groupName: "Record details", columns: ["id", "updated_at"] },
    ],
    // The four streams in a fixed order, so a chain holds the same row on
    // every load and the operator reads position rather than re-reading names.
    // Not "stale first": a board whose rows move is a board that has to be
    // re-read, and the health word is in the row itself.
    defaultSort: { columnName: "stream", direction: "asc" },
  },
  columns: [
    {
      name: "id",
      label: "Checkpoint ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "blockchain_id",
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "stream",
      label: "Scanner stream",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "halted_at",
      label: "Scanner halted",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "halt_reason",
      label: "Halt reason",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "last_error",
      label: "Latest error",
      type: AdminForthDataTypes.TEXT,
    },
    {
      // Declared STRING, not BOOLEAN, so it does NOT take AdminForth's boolean
      // branch (ValueRenderer.vue:60-63). That branch paints `false` a red "No"
      // pill and `true` a green "Yes" one -- exactly inverted here, because
      // true means the scanner has fallen behind. On a four-chain board with
      // every chain healthy it drew four red pills, at 3.73:1, and it was the
      // only badged cell on the page: the loudest thing in the console said
      // "alarm" when nothing was wrong.
      //
      // The enum branch (ValueRenderer.vue:91) renders the label instead. The
      // healthy row is now calm plain text at the table's own contrast, which
      // is what CONSOLE-HOME-PAGE.md asks for -- there is no green tick for
      // health, and every state keeps its word. Colouring "Stale" red is not
      // reachable from a resource config: those classes are vendored.
      //
      // The connector still reads a Postgres boolean and hands back true/false
      // (getFieldValue only coerces when the declared type is BOOLEAN), so the
      // strict `e.value === record[name]` match holds.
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
      label: "Positions behind head",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "next_position",
      label: "Next position to scan",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "observed_position",
      label: "Observed chain head",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "safe_position",
      label: "Safe position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "finalized_position",
      label: "Finalized position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_successful_scan_at",
      label: "Last successful scan",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "node_heads_observed_at",
      label: "Chain heads observed",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "allowlist_revision",
      label: "Asset allowlist revision",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "version",
      label: "Checkpoint version",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "lease_owner",
      label: "Worker holding the lease",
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
      label: "Last updated",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
