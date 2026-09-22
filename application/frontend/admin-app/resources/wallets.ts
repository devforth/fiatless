import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { randomUUID } from "crypto";
import { sensitiveColumn } from "../permissions.js";

export default {
  dataSource: "maindb",
  table: "wallets",
  resourceId: "wallets",
  label: "Wallets",
  recordLabel: (r) => `Wallet ${String(r.id ?? "").slice(0, 8)}`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
    defaultSort: { columnName: "created_at", direction: "desc" },
    showFieldGroups: [
      { groupName: "Wallet identity", columns: ["address", "id"] },
      { groupName: "Record history", columns: ["created_at"] },
    ],
    listPageSize: 25,
    // Known gap: the list cannot name a wallet's chain; that lives in wallet_meta, which is not a console resource.
    pageInjections: {
      show: {
        bottom: [
          { file: "@@/WalletBalances.vue" },
          { file: "@@/RecentTransactions.vue", meta: { field: "wallet_id" } },
        ],
      },
    },
  },
  columns: [
    {
      name: "id",
      label: "Wallet ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      fillOnCreate: ({ initialRecord, adminUser }) => randomUUID(),
      showIn: {
        edit: false,
        list: false,
        create: false,
      },
    },
    {
      name: "address",
      type: AdminForthDataTypes.STRING,
      // wallets holds every derived address, customers' deposit addresses included (see seedRoles.ts).
      ...sensitiveColumn("wallets", "address"),
    },
    {
      name: "meta_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "index",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "derivation_path",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
    },
  ],
} as AdminForthResourceInput;
