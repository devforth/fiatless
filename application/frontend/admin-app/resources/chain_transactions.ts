import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

const hiddenExactColumn = (name: string, label: string) => ({
  name,
  label,
  type: AdminForthDataTypes.STRING,
  showIn: { show: true, list: false },
});

// Canonical confirmation snapshots are read-only. The custom cell displays
// persisted values and never estimates progress from a node head.
export default {
  dataSource: "maindb",
  table: "chain_transactions",
  resourceId: "chain_transactions",
  label: "Canonical Transactions",
  recordLabel: (record) => record.tx_hash || record.id,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "blockchain_id",
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "tx_hash",
      label: "Transaction Hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "state",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/ConfirmationProgress.vue",
        show: "@@/ConfirmationProgress.vue",
      },
      showIn: { show: true, list: true },
    },
    {
      name: "confirmation_mode",
      label: "Mode",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    hiddenExactColumn("required_confirmation_count", "Required Confirmations"),
    hiddenExactColumn("remaining_confirmation_count", "Remaining Confirmations"),
    hiddenExactColumn("progress_percent", "Progress Percent"),
    {
      name: "current_phase",
      label: "Current Phase",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "target_phase",
      label: "Target Phase",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "scanner_stale",
      label: "Scanner Stale",
      type: AdminForthDataTypes.BOOLEAN,
      showIn: { show: true, list: false, filter: true },
    },
    hiddenExactColumn("scanner_lag", "Scanner Lag"),
    {
      name: "confirmation_calculated_at",
      label: "Calculated At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "effective_policy_id",
      label: "Policy ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    hiddenExactColumn("effective_policy_version", "Policy Version"),
    hiddenExactColumn("inclusion_position", "Inclusion Position"),
    hiddenExactColumn("processed_position", "Processed Position"),
    hiddenExactColumn("required_position", "Required Position"),
    {
      name: "inclusion_block_hash",
      label: "Inclusion Block Hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "sender_address",
      label: "Sender",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "recipient_address",
      label: "Recipient",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "fee",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "raw_fee",
      label: "Raw Fee",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "confirmed_at",
      label: "Confirmed At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
    {
      name: "reverted_at",
      label: "Reverted At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
    {
      name: "created_at",
      label: "Created At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
    {
      name: "updated_at",
      label: "Updated At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
  ],
} as AdminForthResourceInput;
