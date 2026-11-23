import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AfterDataSourceResponseFunction } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { CUSTOMER_STATUS, customerStatus } from "../custom/walletListState.js";
import { annotateNetworks } from "./networkFence.js";

const labelStatus: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows = Array.isArray(response) ? response : [];
  for (const row of rows) {
    row.customer_status = CUSTOMER_STATUS[customerStatus(row)].label;
  }
  try {
    await annotateNetworks(rows, adminforth);
  } catch (error: unknown) {
    // The customer still renders; only its network's name and dot are missing.
    console.error(`customer network lookup failed: ${error instanceof Error ? error.message : String(error)}`);
  }
  return { ok: true };
};

// The console's DB role may only SELECT this table; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "deposit_wallets",
  resourceId: "deposit_wallets",
  label: "Customers",
  recordLabel: (r) => String(r.external_id ?? ""),
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    defaultSort: { columnName: "created_at", direction: "desc" },
  },
  // The list is custom/DepositWallets.vue (through api/wallets.ts), the record custom/Customer.vue (through this show hook).
  hooks: {
    show: { afterDatasourceResponse: labelStatus },
  },
  columns: [
    {
      name: "external_id",
      label: "Customer",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "blockchain_id",
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "address",
      label: "Deposit address",
      type: AdminForthDataTypes.STRING,
      // A deposit address links one customer to everything they ever sent.
      ...sensitiveColumn("deposit_wallets", "address"),
    },
    {
      // Half of an XRPL deposit address, so it shares the address's key, as on the list.
      name: "routing_tag",
      label: "Tag",
      type: AdminForthDataTypes.STRING,
      ...sensitiveColumn("deposit_wallets", "address", { list: false, filter: false }),
    },
    {
      name: "customer_status",
      label: "Status",
      virtual: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false, show: true, filter: false, create: false, edit: false },
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
    },
    // Hidden columns still reach the record: the hook and the customer page's Details read them.
    { name: "id", primaryKey: true, type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "actual_address_type", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "status", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "history_sync_status", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "history_sync_failure_code", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "history_sync_failure_message", type: AdminForthDataTypes.TEXT, showIn: { all: false } },
    { name: "history_sync_completed_at", type: AdminForthDataTypes.DATETIME, showIn: { all: false } },
    { name: "attempt_count", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "failure_code", type: AdminForthDataTypes.STRING, showIn: { all: false } },
    { name: "failure_message", type: AdminForthDataTypes.TEXT, showIn: { all: false } },
    { name: "last_error", type: AdminForthDataTypes.TEXT, showIn: { all: false } },
    { name: "updated_at", type: AdminForthDataTypes.DATETIME, showIn: { all: false } },
  ],
} as AdminForthResourceInput;
