import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";

// The console's DB role may only SELECT this table; the action flags below are only UI.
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
      name: "id",
      label: "Deposit wallet ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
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
      // A deposit address links one customer to everything they ever sent.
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
      // Mirrors deposit_wallets_status_check.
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
      // Not cosmetic: sweeps require 'completed', so a wallet stuck at 'pending' is never swept.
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
