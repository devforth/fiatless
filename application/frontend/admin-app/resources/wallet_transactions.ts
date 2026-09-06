import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// One row per wallet, asset and transaction, straight from
// public.wallet_transactions. Read-only: fiatless_admin holds SELECT on the
// view and nothing else, so the flags below are a UI courtesy and the database
// is what enforces it.
//
// Deliberately absent from index.ts's `menu`. This screen is reached by
// clicking an asset's transaction count on a wallet, which arrives with
// wallet_id and chain_asset_id already filtered (custom/consoleUrl.ts). Opened
// cold from a sidebar it would be every movement of every wallet on every
// chain, which is not a question anyone asked.
export default {
  dataSource: "maindb",
  table: "wallet_transactions",
  resourceId: "wallet_transactions",
  label: "Wallet Transactions",
  recordLabel: (r) => `${r.tx_hash || r.id}`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // A wallet history reads backwards from now. `event_time` is the block
    // time, not the row's confirmation stamp, so this really is chain order.
    defaultSort: { columnName: "event_time", direction: "desc" },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "event_time",
      label: "Time",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: true, filter: true },
    },
    {
      // STRING, never DECIMAL: ValueRenderer.vue puts a decimal column through
      // parseFloat, and no amount on this console is ever a JavaScript float.
      // The cell prints it exactly, signed, with the row's own symbol.
      name: "wallet_amount",
      label: "Amount",
      type: AdminForthDataTypes.STRING,
      components: {
        list: "@@/WalletAmount.vue",
        show: "@@/WalletAmount.vue",
      },
      showIn: { show: true, list: true, filter: false },
    },
    {
      // The amount cell already prints the symbol; this is here to filter by.
      name: "symbol",
      label: "Asset",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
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
      // Read by ConfirmationProgress.vue to build "5 / 19". A list request
      // fetches every declared column regardless of showIn.list
      // (adminforth/dist/modules/restApi.js: selectedDataSourceColumns is
      // undefined when source === 'list'), which is how the same cell works on
      // the chain_transactions list.
      name: "required_confirmation_count",
      label: "Required Confirmations",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      // Also read by that cell: it picks the count branch on this value.
      name: "confirmation_mode",
      label: "Mode",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "sender_address",
      label: "From",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "recipient_address",
      label: "To",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "fee",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "confirmed_at",
      label: "Confirmed At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "block_position",
      label: "Block",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      // The two columns the wallet screen's link filters on. Plain strings, not
      // foreign resources: the link puts a raw uuid in the query string and the
      // connector has to match it as-is.
      name: "wallet_id",
      label: "Wallet",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: true },
    },
    {
      name: "chain_asset_id",
      label: "Chain Asset",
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
      // Click through to the canonical record, which carries the confirmation
      // phases, positions and policy this view does not expose.
      name: "chain_transaction_id",
      label: "Canonical Transaction",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "chain_transactions" },
      showIn: { show: true, list: false, filter: true },
    },
  ],
} as AdminForthResourceInput;
