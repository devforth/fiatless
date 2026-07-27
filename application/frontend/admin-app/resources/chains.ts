import { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResource,
  AdminForthResourceColumn,
  AdminForthResourceInput,
} from "adminforth";
import ForeignInlineListPlugin from "@adminforth/foreign-inline-list";
import { randomUUID } from "crypto";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

// Chains are the logical blockchain families (Tron, Ethereum, …). Their concrete
// networks are the Blockchains resource, which links back here via chain_id.
export default {
  dataSource: "maindb",
  table: "chains",
  resourceId: "chains",
  label: "Chains",
  recordLabel: (r) => `🔗 ${r.name} (${r.code})`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
  },
  plugins: [
    new ForeignInlineListPlugin({
      foreignResourceId: "blockchains",
      modifyTableResourceConfig: (resourceConfig: AdminForthResource) => {
        const chainIdColumn = resourceConfig.columns.find(
          (column: AdminForthResourceColumn) => column.name === "chain_id",
        );
        if (chainIdColumn) {
          chainIdColumn.showIn = {
            show: true,
            list: false,
            edit: false,
            create: false,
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
      name: "chain",
      label: "Chain",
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
          meta: {
            fiatlessBaseUrl: FIATLESS_BASE_URL,
          },
        },
      },
    },
    {
      name: "code",
      type: AdminForthDataTypes.STRING,
      required: true,
      isUnique: true,
      editingNote: {
        create: "Immutable external codec identity after creation.",
      },
      showIn: { list: false, edit: false },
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
      name: "native_coin_id",
      type: AdminForthDataTypes.STRING,
      foreignResource: {
        resourceId: "coins",
      },
      showIn: { list: false },
    },
    {
      name: "logo_url",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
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
