import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";

export default {
  dataSource: "maindb",
  table: "wallets",
  resourceId: "wallets",
  label: "Wallets",
  recordLabel: (r) => `Wallet ${String(r.id ?? "").slice(0, 8)}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    defaultSort: { columnName: "created_at", direction: "desc" },
    listPageSize: 25,
    pageInjections: {
      show: {
        bottom: [
          { file: "@@/components/WalletBalances.vue" },
          { file: "@@/components/RecentTransactions.vue", meta: { field: "wallet_id" } },
        ],
      },
    },
  },
  columns: [
    {
      name: "address",
      type: AdminForthDataTypes.STRING,
      // wallets holds every derived address, customers' deposit addresses included (see seedRoles.ts).
      ...sensitiveColumn("wallets", "address"),
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "id",
      label: "ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: false, create: false, edit: false },
    },
    {
      name: "meta_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "derivation_index",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "derivation_path",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
  ],
} as AdminForthResourceInput;
