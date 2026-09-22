import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AfterDataSourceResponseFunction } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { CUSTOMER_STATUS, customerStatus } from "../custom/walletListState.js";

const labelStatus: AfterDataSourceResponseFunction = async ({ response }) => {
  for (const row of Array.isArray(response) ? response : []) {
    row.customer_status = CUSTOMER_STATUS[customerStatus(row)].label;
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
    pageInjections: {
      show: {
        bottom: [
          { file: "@@/RecentTransactions.vue", meta: { resourceId: "payments", field: "deposit_wallet_id", title: "Payments" } },
          { file: "@@/CustomerDetails.vue" },
        ],
      },
    },
  },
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
      // Plain text, not the foreign link: a merchant cannot open network pages.
      components: { show: "@@/LedgerChain.vue" },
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
    // Hidden columns still reach the record: the hook and CustomerDetails.vue (below the payments) read them.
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
