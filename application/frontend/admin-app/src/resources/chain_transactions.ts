import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { shortAddress } from "../../custom/shared/addressDisplay.js";
import { TRANSACTION_STATES, transactionStateBadge } from "../../custom/shared/transactionState.js";

const showOnly = { show: true, list: false, filter: false };

// The confirmation cell reads these from the row, so they stay declared but are not shown twice.
const rowOnly = (name: string) => ({
  name,
  type: AdminForthDataTypes.STRING,
  showIn: { all: false },
});

// Read-only snapshots: the confirmation cell shows persisted values and never estimates from a node head.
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
    defaultSort: { columnName: "confirmation_calculated_at", direction: "desc" },
    // PaymentArrivals renders only for a role holding its door, and only while the payment left something undecided.
    pageInjections: {
      show: { bottom: ["@@/components/BitcoinTransactionFlow.vue", "@@/components/PaymentArrivals.vue"] },
    },
    showFieldGroups: [
      {
        groupName: "Transaction",
        columns: [
          "blockchain_id",
          "tx_hash",
          "state",
          "sender_address",
          "recipient_address",
          "fee",
          "confirmed_at",
          "reverted_at",
        ],
      },
      {
        groupName: "Confirmation",
        columns: [
          "current_confirmation_count",
          "scanner_stale",
          "scanner_lag",
          "inclusion_position",
          "inclusion_block_hash",
          "processed_position",
          "required_position",
          "effective_policy_id",
          "effective_policy_version",
          "confirmation_calculated_at",
        ],
      },
      { groupName: "Identifiers", columns: ["id", "raw_fee", "created_at", "updated_at"] },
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
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "tx_hash",
      label: "Transaction",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "state",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      enum: TRANSACTION_STATES.map((value) => ({ value, label: transactionStateBadge(value).label })),
      components: { list: "@@/components/TransactionState.vue", show: "@@/components/TransactionState.vue" },
    },
    {
      name: "current_confirmation_count",
      label: "Confirmations",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/components/ConfirmationProgress.vue",
        show: "@@/components/ConfirmationProgress.vue",
      },
      showIn: { show: true, list: true, filter: false },
    },
    rowOnly("required_confirmation_count"),
    rowOnly("remaining_confirmation_count"),
    rowOnly("progress_percent"),
    {
      // STRING, not BOOLEAN, for the same reason as chain_sync_checkpoints.ts: true is the bad answer here.
      name: "scanner_stale",
      label: "Scanner",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: false, label: "Scanning" },
        { value: true, label: "Stale" },
      ],
      showIn: { show: true, list: false, filter: true },
    },
    { name: "scanner_lag", label: "Scanner lag", type: AdminForthDataTypes.STRING, showIn: showOnly },
    {
      name: "confirmation_calculated_at",
      label: "Last check",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: true, filter: false },
    },
    { name: "effective_policy_id", label: "Policy ID", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "effective_policy_version", label: "Policy version", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "inclusion_position", label: "Block", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "inclusion_block_hash", label: "Block hash", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "processed_position", label: "Processed up to", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "required_position", label: "Confirms at block", type: AdminForthDataTypes.STRING, showIn: showOnly },
    {
      name: "sender_address",
      label: "From",
      type: AdminForthDataTypes.STRING,
      components: { show: "@@/components/TransactionParty.vue" },
      ...sensitiveColumn("chain_transactions", "sender_address", { list: false, filter: false }),
    },
    {
      name: "recipient_address",
      label: "To",
      type: AdminForthDataTypes.STRING,
      components: { show: "@@/components/TransactionParty.vue" },
      ...sensitiveColumn("chain_transactions", "recipient_address", { list: false, filter: false }),
    },
    { name: "fee", label: "Network fee", type: AdminForthDataTypes.STRING, showIn: showOnly },
    { name: "raw_fee", label: "Raw fee", type: AdminForthDataTypes.STRING, showIn: showOnly },
    {
      name: "confirmed_at",
      label: "Confirmed",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: true },
    },
    { name: "reverted_at", label: "Reverted", type: AdminForthDataTypes.DATETIME, showIn: showOnly },
    { name: "created_at", label: "Created", type: AdminForthDataTypes.DATETIME, showIn: showOnly },
    { name: "updated_at", label: "Updated", type: AdminForthDataTypes.DATETIME, showIn: showOnly },
  ],
} as AdminForthResourceInput;
