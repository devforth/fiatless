import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { randomUUID } from "crypto";
import { sensitiveColumn } from "../permissions.js";

export default {
  dataSource: "maindb",
  table: "wallets",
  resourceId: "wallets",
  label: "Wallets",
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
    // The show page is otherwise id/address/created_at; the panel is what makes
    // it a wallet screen. It reads the wallet_asset_balances view over its own
    // endpoint, so nothing here widens the resource.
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
      // The treasury's own on-chain identity: public on the chain, but naming
      // it here is reconnaissance a read-only role does not need.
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
      type: AdminForthDataTypes.DATETIME,
    },
  ],
} as AdminForthResourceInput;
