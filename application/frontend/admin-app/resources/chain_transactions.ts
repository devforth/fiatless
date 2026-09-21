import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { shortAddress } from "../custom/addressDisplay.js";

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
  recordLabel: (record) => `Canonical transaction ${shortAddress(record.tx_hash || record.id)}`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // Newest snapshot first: this table only grows, and the row an operator
    // opens it for is the one that was just recalculated.
    defaultSort: { columnName: "confirmation_calculated_at", direction: "desc" },
    pageInjections: { show: { afterBreadcrumbs: ["@@/BitcoinTransactionFlow.vue"] } },
    showFieldGroups: [
      { groupName: "Transaction", columns: ["blockchain_id", "tx_hash", "state", "sender_address", "recipient_address", "fee", "raw_fee"] },
      { groupName: "Confirmation", columns: ["current_confirmation_count", "confirmation_mode", "required_confirmation_count", "remaining_confirmation_count", "progress_percent", "current_phase", "target_phase", "confirmation_calculated_at"] },
      { groupName: "Chain evidence", columns: ["scanner_stale", "scanner_lag", "effective_policy_id", "effective_policy_version", "inclusion_position", "processed_position", "required_position", "inclusion_block_hash"] },
      { groupName: "Record history", columns: ["id", "confirmed_at", "reverted_at", "created_at", "updated_at"] },
    ],
  },
  columns: [
    {
      name: "id",
      label: "Transaction ID",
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
      name: "tx_hash",
      label: "Transaction Hash",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "state",
      label: "Confirmation state",
      type: AdminForthDataTypes.STRING,
      components: { show: "@@/TransactionState.vue" },
    },
    {
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/ConfirmationProgress.vue",
        show: "@@/ConfirmationProgress.vue",
      },
    },
    {
      name: "confirmation_mode",
      label: "Confirmation mode",
      type: AdminForthDataTypes.STRING,
    },
    hiddenExactColumn("required_confirmation_count", "Required Confirmations"),
    hiddenExactColumn("remaining_confirmation_count", "Remaining Confirmations"),
    hiddenExactColumn("progress_percent", "Progress (%)"),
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
      // Same inversion as the Chain Sync board: AdminForth's boolean cell
      // paints `false` a red "No" and `true` a green "Yes", and here `true` is
      // the bad answer. STRING + enum takes the label branch instead, so the
      // healthy row reads calm and the stale one says so. See
      // resources/chain_sync_checkpoints.ts for the full reasoning.
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
      showIn: { show: true, list: false, filter: true },
    },
    hiddenExactColumn("scanner_lag", "Scanner Lag"),
    {
      name: "confirmation_calculated_at",
      label: "Last confirmation check",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "effective_policy_id",
      label: "Confirmation policy ID",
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
      components: { show: "@@/TransactionParty.vue" },
      ...sensitiveColumn("chain_transactions", "sender_address", { list: false }),
    },
    {
      name: "recipient_address",
      label: "Recipient",
      type: AdminForthDataTypes.STRING,
      components: { show: "@@/TransactionParty.vue" },
      ...sensitiveColumn("chain_transactions", "recipient_address", { list: false }),
    },
    {
      name: "fee",
      label: "Network fee",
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
