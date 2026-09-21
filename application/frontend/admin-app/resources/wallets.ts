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
    // A deployment has one wallet per chain plus its deposit wallets: eleven
    // rows here paginated at ten, so the eleventh lived on page two of a two
    // page catalogue.
    listPageSize: 25,
    // NOT FIXED HERE, and it is the biggest thing wrong with this list: it
    // never says which chain a wallet is on. `wallets` carries no
    // blockchain_id -- the chain is wallet_meta.blockchain_id, one join away,
    // granted to fiatless_admin but not registered as a console resource, so
    // neither a foreignResource nor a hook can reach it from this file.
    // Registering wallet_meta is ~15 lines here plus two in index.ts, which
    // this partition does not own. Guessing it from the registered resources
    // instead would answer for deposit wallets and silently print nothing for
    // the treasury.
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
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
    },
  ],
} as AdminForthResourceInput;
