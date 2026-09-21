import { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResource,
  AdminForthResourceColumn,
  AdminForthResourceInput,
} from "adminforth";
import ForeignInlineListPlugin from "@adminforth/foreign-inline-list";
import { randomUUID } from "crypto";

// Chains are the logical blockchain families (Tron, Ethereum, …). Their concrete
// networks are the Blockchains resource, which links back here via chain_id.
export default {
  dataSource: "maindb",
  table: "chains",
  resourceId: "chains",
  label: "Chains",
  recordLabel: (r) => `${r.name} (${r.code})`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    // A catalogue, so alphabetical. `chain` is the virtual cell that renders
    // the logo and cannot be sorted on; `name` is the value behind it.
    defaultSort: { columnName: "name", direction: "asc" },
    showFieldGroups: [
      { groupName: "Chain family", columns: ["name", "symbol", "native_coin_id", "is_active"] },
      { groupName: "Networks", columns: [], noTitle: true },
      { groupName: "Registry details", columns: ["id", "code", "logo_url"] },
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
      label: "Chain ID",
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
        },
      },
    },
    {
      name: "code",
      label: "Family code",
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
      label: "Logo file",
      type: AdminForthDataTypes.STRING,
      showIn: { list: false },
    },
    {
      // The word an operator thinks in, not Yes/No, and deliberately not
      // AdminForth's boolean cell: that one paints "No" in red-400 on the
      // pill's own gray-700 (ValueRenderer.vue:62), which measures 3.73:1 --
      // the failing half of the pair is the state that says a chain is
      // switched off. The pill already carries its own background, so the fix
      // is not another background; it is dropping a badge that cannot clear
      // 4.5:1 from here and letting the cell read at the table's own contrast,
      // where the word alone carries the state.
      name: "is_active",
      label: "Family status",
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
