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
  // blockchain_id declares a foreignResource, so AdminForth has already
  // rewritten it to `{ label, pk }` by the time a record label is built --
  // template-stringing the object printed "Show [object Object] / v1" in the
  // breadcrumb of every policy record. Read the hydrated label, and fall back
  // to the raw value for the paths that do not post-process (custom/
  // addressDisplay.ts:foreignKeyOf documents the same asymmetry for hooks).
  recordLabel: (record) => {
    const blockchain = record.blockchain_id as { label?: string; pk?: string } | string | null;
    // The pk is the fallback, not "": a breadcrumb that names no chain is
    // worse than one naming a uuid, because the whole point of the row is
    // which chain's rule it is.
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
    // The live policy per chain; newest activation first, so a chain whose
    // rule was just changed is the row at the top.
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
      // Off the list: a uuid was the widest and most prominent column on a
      // four-row table, and it identifies a row in confirmation_policies that
      // this console's role cannot read anyway. The show page keeps it, beside
      // the panel that prints the rule it names.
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
