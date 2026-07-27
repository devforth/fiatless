import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The mutable head is safe to inspect, but policy activation remains an
// audited provisioning operation outside AdminForth in v1.
export default {
  dataSource: "maindb",
  table: "confirmation_policy_heads",
  resourceId: "confirmation_policy_heads",
  label: "Active Confirmation Policies",
  recordLabel: (record) => `${record.blockchain_id} / v${record.policy_version}`,
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
  },
  columns: [
    {
      name: "blockchain_id",
      primaryKey: true,
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "policy_id",
      label: "Policy ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "policy_version",
      label: "Version",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true },
    },
    {
      name: "activated_by",
      label: "Activated By",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "activation_reason",
      label: "Activation Reason",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false },
    },
    {
      name: "activated_at",
      label: "Activated At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: true, filter: true },
    },
    {
      name: "created_at",
      label: "Created At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
    {
      name: "updated_at",
      label: "Updated At",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
  ],
} as AdminForthResourceInput;
