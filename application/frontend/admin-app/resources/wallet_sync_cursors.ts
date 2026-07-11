import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Read-only view of the wallet history sync engine's progress
// (internal/walletsync). One row per (provider, stream, blockchain, wallet
// address, token contract). No writes, no keys, no raw provider payloads.
export default {
  dataSource: "maindb",
  table: "wallet_sync_cursors",
  resourceId: "wallet_sync_cursors",
  label: "Wallet Sync",
  recordLabel: (r) => `🔄 ${r.provider}/${r.stream}`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "provider",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "stream",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
      label: "Blockchain",
      foreignResource: {
        resourceId: "blockchains",
      },
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "wallet_address",
      type: AdminForthDataTypes.STRING,
      label: "Wallet Address",
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "token_contract",
      type: AdminForthDataTypes.STRING,
      label: "Token Contract",
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "last_block_number",
      type: AdminForthDataTypes.STRING,
      label: "Last Block",
      showIn: { show: true, list: true },
    },
    {
      name: "last_block_timestamp",
      type: AdminForthDataTypes.STRING,
      label: "Last Block TS (ms)",
      showIn: { show: true, list: false },
    },
    {
      name: "last_tx_id",
      type: AdminForthDataTypes.STRING,
      label: "Last Tx",
      showIn: { show: true, list: false },
    },
    {
      name: "backfill_completed_at",
      type: AdminForthDataTypes.DATETIME,
      label: "Backfill Done",
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "last_synced_at",
      type: AdminForthDataTypes.DATETIME,
      label: "Last Synced",
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "last_error",
      type: AdminForthDataTypes.TEXT,
      label: "Last Error",
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "token_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "wallet_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "last_page_token",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      label: "Updated",
      showIn: { show: true, list: true },
    },
  ],
} as AdminForthResourceInput;
