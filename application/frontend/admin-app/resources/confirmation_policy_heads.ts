import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The head names the live policy version; the rule it names lives in
// confirmation_policies, which the console's role cannot read. The injected
// panel shows the rule itself from the backend's own /api/v1/networks, and
// carries the door that activates the next version, gated on
// custom:confirmation_policy.configure. No seeded role is granted that key, so
// today only a `*` holder passes it (permissions.ts, seedRoles.ts).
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
    pageInjections: {
      show: { bottom: { file: "@@/ConfirmationPolicyPanel.vue" } },
    },
  },
  columns: [
    {
      name: "blockchain_id",
      primaryKey: true,
      label: "Blockchain",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "policy_id",
      label: "Policy ID",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "policy_version",
      label: "Version",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "activated_by",
      label: "Activated By",
      type: AdminForthDataTypes.STRING,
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
