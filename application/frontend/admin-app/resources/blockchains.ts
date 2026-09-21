import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

export default {
  dataSource: "maindb",
  table: "blockchains",
  resourceId: "blockchains",
  label: "Blockchains",
  recordLabel: (r) => `${r.name} (${r.network})`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
    // A catalogue, so alphabetical, and a network holds its row across
    // reloads.
    defaultSort: { columnName: "name", direction: "asc" },
    showFieldGroups: [
      { groupName: "Network", columns: ["name", "chain_id", "network", "symbol", "explorer_url"] },
      { groupName: "Registry details", columns: ["id", "created_at"] },
    ],
    // Every slot here takes one declaration or an array of them
    // (adminforth/dist/types/Common.d.ts, pageInjections); the arrays render
    // in order.
    pageInjections: {
      list: {
        beforeActionButtons: ['@@/AddEVMChain.vue', '@@/AddToken.vue'],
        customActionIcons: '@@/SweepNow.vue',
      },
      show: {
        bottom: [
          '@@/AssetsPanel.vue',
          '@@/SweepPanel.vue',
          { file: '@@/RecentTransactions.vue', meta: { field: 'blockchain_id' } },
        ],
      },
    }
  },
  columns: [
    {
      name: "id",
      label: "Network ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { all: false, show: true },
    },
    {
      name: "chain_id",
      label: "Chain family",
      type: AdminForthDataTypes.STRING,
      foreignResource: {
        resourceId: "chains",
      },
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: false,
        edit: false,
      },
    },
    {
      name: "name",
      type: AdminForthDataTypes.STRING,
      showIn: { create: false },
    },
    {
      name: "symbol",
      label: "Native symbol",
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: true,
        list: false,
        filter: false,
        create: false,
      },
    },
    {
      name: "network",
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: true,
        list: true,
        filter: true,
        create: false,
      },
    },
    {
      name: "logo_url",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "explorer_url",
      label: "Block explorer",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "created_at",
      label: "Registered at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false, show: true },
    },
  ],
} as AdminForthResourceInput;
