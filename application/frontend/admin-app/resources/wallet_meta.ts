import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Internal lookup resource only: the sweeping-session flow page needs the
// destination (main) wallet, which lives here. It is intentionally kept out of
// the sidebar menu and read-only.
export default {
  dataSource: "maindb",
  table: "wallet_meta",
  resourceId: "wallet_meta",
  label: "Wallet Meta",
  recordLabel: (r) => `${r.main_wallet}`,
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
      name: "main_wallet",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true },
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      showIn: { show: true, list: true },
    },
    {
      name: "last_index",
      type: AdminForthDataTypes.INTEGER,
      showIn: { show: true },
    },
  ],
} as AdminForthResourceInput;
