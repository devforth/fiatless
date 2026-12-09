import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResource, AdminForthResourceColumn, AdminForthResourceInput } from "adminforth";
import ForeignInlineListPlugin from "@adminforth/foreign-inline-list";

// Chains are blockchain families (Tron, Ethereum); their concrete networks are the blockchains resource.
export default {
  dataSource: "maindb",
  table: "chains",
  resourceId: "chains",
  label: "Chain Families",
  recordLabel: (r) => `${r.name} (${r.code})`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // Sorted by name: the virtual chain cell cannot be sorted on.
    defaultSort: { columnName: "name", direction: "asc" },
    showFieldGroups: [
      { groupName: "Family", columns: ["name", "symbol", "native_coin_id", "is_active"] },
      { groupName: "Networks", columns: [], noTitle: true },
      { groupName: "Record", columns: ["id", "code", "logo_url"] },
    ],
  },
  plugins: [
    new ForeignInlineListPlugin({
      foreignResourceId: "blockchains",
      placeInGroup: { name: "Networks", position: 0 },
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
      label: "ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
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
          file: "@@/components/IdentityCell.vue",
        },
      },
    },
    {
      name: "code",
      label: "Code",
      type: AdminForthDataTypes.STRING,
      required: true,
      isUnique: true,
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
      label: "Native symbol",
      type: AdminForthDataTypes.STRING,
      required: true,
      showIn: { list: false },
    },
    {
      name: "native_coin_id",
      label: "Native coin",
      type: AdminForthDataTypes.STRING,
      foreignResource: {
        resourceId: "coins",
      },
      showIn: { list: false },
    },
    {
      name: "logo_url",
      label: "Logo",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      // Not AdminForth's boolean cell: its red "No" pill fails contrast and cannot be themed.
      name: "is_active",
      label: "Status",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: true, label: "Active" },
        { value: false, label: "Off" },
      ],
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
