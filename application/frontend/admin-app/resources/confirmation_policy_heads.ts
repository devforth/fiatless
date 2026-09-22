import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The console's role cannot read confirmation_policies; the injected panel shows the rule from the backend instead.
export default {
  dataSource: "maindb",
  table: "confirmation_policy_heads",
  resourceId: "confirmation_policy_heads",
  label: "Active Confirmation Policies",
  // blockchain_id arrives as { label, pk } on paths that hydrate foreign keys, and as the raw uuid on the rest.
  recordLabel: (record) => {
    const blockchain = record.blockchain_id as { label?: string; pk?: string } | string | null;
    const name =
      typeof blockchain === "string"
        ? blockchain
        : (blockchain?.label ?? blockchain?.pk ?? "unknown chain");
    return `${name} · v${record.policy_version}`;
  },
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    defaultSort: { columnName: "activated_at", direction: "desc" },
    showFieldGroups: [
      { groupName: "Active policy", columns: ["blockchain_id", "policy_version"] },
      { groupName: "Activation", columns: ["activated_by", "activated_at", "activation_reason"] },
      { groupName: "Record references", columns: ["policy_id", "created_at", "updated_at"] },
    ],
    pageInjections: {
      show: { afterBreadcrumbs: { file: "@@/ConfirmationPolicyPanel.vue" } },
    },
  },
  columns: [
    {
      name: "blockchain_id",
      primaryKey: true,
      label: "Network",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "blockchains" },
    },
    {
      name: "policy_id",
      label: "Policy ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false },
    },
    {
      name: "policy_version",
      label: "Version",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "activated_by",
      label: "Activated by",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "activation_reason",
      label: "Activation reason",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false },
    },
    {
      name: "activated_at",
      label: "Activated at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "created_at",
      label: "Created at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
    {
      name: "updated_at",
      label: "Updated at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
  ],
} as AdminForthResourceInput;
