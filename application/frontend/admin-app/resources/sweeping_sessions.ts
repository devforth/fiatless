import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AdminUser } from "adminforth";
import { randomUUID } from "crypto";

async function allowedForSuperAdmin({
  adminUser,
}: {
  adminUser: AdminUser;
}): Promise<boolean> {
  return adminUser.dbUser.role === "superadmin";
}

export default {
  dataSource: "maindb",
  table: "sweeping_sessions",
  resourceId: "sweeping_sessions",
  label: "Sweeping Sessions",
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: {
      edit: false,
      delete: false,
      create: false,
    },
    // The show page is fully replaced by the custom money-flow panel below.
    // Every column is hidden from `show` so AdminForth renders no default field
    // card (it only renders the card when at least one column has showIn.show).
    pageInjections: {
      list: {
        beforeActionButtons: "@@/RunSweeping.vue",
      },
      show: {
        bottom: "@@/SweepingSessionFlow.vue",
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
        show: false,
        edit: false,
        create: false,
      },
    },
    {
      name: "wallet_meta_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "token_id",
      type: AdminForthDataTypes.STRING,
      foreignResource: {
        resourceId: "tokens",
      },
      showIn: {
        show: false,
        list: true,
        filter: true,
        edit: false,
        create: false,
      },
    },
    {
      // DB column is DECIMAL(38,18); it was previously mistyped as BOOLEAN, which
      // made the connector coerce the threshold to `true`/`false`.
      name: "min_amount_threshold",
      type: AdminForthDataTypes.DECIMAL,
      showIn: { all: false },
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "meta",
      type: AdminForthDataTypes.JSON,
      showIn: { all: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: {
        show: false,
      },
    },
  ],
} as AdminForthResourceInput;
