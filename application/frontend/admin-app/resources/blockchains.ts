import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AdminUser } from "adminforth";

export default {
  dataSource: "maindb",
  table: "blockchains",
  resourceId: "blockchains",
  label: "Blockchains",
  recordLabel: (r) => `🔗 ${r.name} (${r.network})`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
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
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "chain_id",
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
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
  ],
} as AdminForthResourceInput;
