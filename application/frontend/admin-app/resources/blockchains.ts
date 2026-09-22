import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

export default {
  dataSource: "maindb",
  table: "blockchains",
  resourceId: "blockchains",
  label: "Networks",
  recordLabel: (r) => `${r.name} (${r.network})`,
  // List and show are custom pages (Blockchains.vue, NetworkDetail.vue); the columns shape a chain family's inline list.
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
    defaultSort: { columnName: "name", direction: "asc" },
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
      label: "Explorer",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      label: "Registered at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false, show: true },
    },
  ],
} as AdminForthResourceInput;
