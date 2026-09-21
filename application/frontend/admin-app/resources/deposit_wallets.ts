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
  recordLabel: (r) => `Deposit wallet ${String(r.id ?? "").slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    defaultSort: { columnName: "created_at", direction: "desc" },
    showFieldGroups: [
      { groupName: "Deposit destination", columns: ["blockchain_id", "address", "actual_address_type", "routing_tag", "status"] },
      { groupName: "Allocation request", columns: ["external_id", "wallet_id", "requested_address_type"] },
      { groupName: "History synchronization", columns: ["history_sync_status", "history_sync_completed_at", "history_sync_failure_code", "history_sync_failure_message"] },
      { groupName: "Allocation attempts", columns: ["attempt_count", "failure_code", "failure_message", "last_error", "completed_at"] },
      { groupName: "Record history", columns: ["id", "created_at", "updated_at"] },
    ],
  },
  columns: [
    {
      // Off the list, with failure_code below. Twelve columns
      // overflowed the table by 137px -- "Created At" was cut mid-value -- and
      // three raw uuids wrapped every row to four lines, 113px each, for the
      // same data the wallet screen's panel renders at 40px. The row opens the
      // record; the uuid was paying for a quarter of the table width.
      name: "id",
      label: "Deposit wallet ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      // "Bitcoin (SIGNET)", as the same field already reads on Transactions
      // and Canonical Transactions. It was the one screen showing a uuid.
      name: "blockchain_id",
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "wallet_id",
      label: "Wallet ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "external_id",
      label: "External reference",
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
      label: "Requested address type",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "actual_address_type",
      label: "Address type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "routing_tag",
      label: "Routing tag",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // The four values deposit_wallets_status_check allows, and a dropdown in
      // the filter panel instead of a box you have to type the exact string
      // into.
      name: "status",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "queued", label: "Queued" },
        { value: "allocating", label: "Allocating" },
        { value: "active", label: "Active" },
        { value: "failed", label: "Failed" },
      ],
    },
    {
      // Not cosmetic: six sweep queries require 'completed', so a wallet stuck
      // at 'pending' is a wallet whose deposits are never swept.
      name: "history_sync_status",
      label: "History sync",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "pending", label: "Pending" },
        { value: "running", label: "Running" },
        { value: "completed", label: "Completed" },
        { value: "failed", label: "Failed" },
      ],
    },
    {
      name: "history_sync_failure_code",
      label: "History failure code",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "history_sync_failure_message",
      label: "History failure details",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "history_sync_completed_at",
      label: "History completed",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "attempt_count",
      label: "Allocation attempts",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // "-" on every row, next to history_sync_failure_code which is already
      // show-only. A column that is empty until an allocation fails belongs on
      // the record, beside the message that explains it -- not in the list,
      // where it clipped Created At off the right edge.
      name: "failure_code",
      label: "Allocation failure code",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "failure_message",
      label: "Allocation failure details",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "last_error",
      label: "Last allocation error",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "completed_at",
      label: "Allocation completed",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      label: "Created",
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
