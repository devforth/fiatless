import { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResource,
  AdminForthResourceColumn,
  AdminForthResourceInput,
} from "adminforth";
import ForeignInlineListPlugin from "@adminforth/foreign-inline-list";
import { randomUUID } from "crypto";

// Coins are the logical assets (USDT, ETH, …). Their per-network deployments are
// the Tokens resource, which links back here via coin_id.
export default {
  dataSource: "maindb",
  table: "coins",
  resourceId: "coins",
  label: "Coins",
  recordLabel: (r) => `${r.symbol} (${r.code})`,
  options: {
    // Read-only by construction: the console's database role holds SELECT only
    // on coins. The "New coin" dialog is the door; it asks the backend to
    // write the row through the audited proxy in api/coins.ts.
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    pageInjections: {
      list: {
        beforeActionButtons: "@@/AddCoin.vue",
      },
    },
  },
  plugins: [
    new ForeignInlineListPlugin({
      foreignResourceId: "tokens",
      modifyTableResourceConfig: (resourceConfig: AdminForthResource) => {
        const coinIdColumn = resourceConfig.columns.find(
          (column: AdminForthResourceColumn) => column.name === "coin_id",
        );
        if (coinIdColumn) {
          coinIdColumn.showIn = {
            show: true,
            list: false,
            edit: true,
            create: true,
            filter: false,
          };
        }
        resourceConfig.options!.listPageSize = 5;
      },
    }),
  ],
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      fillOnCreate: () => randomUUID(),
      showIn: { list: false, edit: false, create: false },
    },
    {
      name: "coin",
      label: "Coin",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      showIn: {
        show: false,
        list: true,
        filter: false,
        edit: false,
        create: false,
      },
      components: {
        list: {
          file: "@@/IdentityCell.vue",
        },
      },
    },
    {
      name: "code",
      type: AdminForthDataTypes.STRING,
      required: true,
      isUnique: true,
      editingNote: {
        edit: "The code is the coin's stable external identity — avoid changing it.",
      },
      showIn: { list: false },
    },
    {
      name: "name",
      type: AdminForthDataTypes.STRING,
      required: true,
      showIn: { list: false },
    },
    {
      name: "symbol",
      type: AdminForthDataTypes.STRING,
      required: true,
      showIn: { list: false },
    },
    {
      name: "logo_url",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      name: "meta",
      label: "Metadata (rate source mappings)",
      type: AdminForthDataTypes.JSON,
      showIn: { show: true, list: false, filter: false, edit: false, create: false },
    },
    {
      name: "is_active",
      label: "Is active",
      type: AdminForthDataTypes.BOOLEAN,
      required: true,
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
  ],
} as AdminForthResourceInput;
