import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

export default {
  dataSource: "maindb",
  table: "sweeps",
  resourceId: "sweeps",
  label: "Sweeps",
  recordLabel: (r) => `${r.id}`,
  options: {
    // `create` was left unset, which in AdminForth means allowed. The database
    // grants fiatless_admin SELECT and nothing else here, so the attempt would
    // have failed — but the button was there, and the matrix test now refuses
    // any console mutation that is not in roles.ts.
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
  },
  columns: [
    {
      name: "transaction_id",
      type: AdminForthDataTypes.STRING,
      primaryKey: true,
      showIn: { all: false },
    },
    {
      name: "sweeping_session_id",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "error_message",
      type: AdminForthDataTypes.STRING,
      showIn: { all: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { all: false },
    },
  ],
} as AdminForthResourceInput;
