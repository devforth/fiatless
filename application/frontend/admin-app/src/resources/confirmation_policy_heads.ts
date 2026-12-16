import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AfterDataSourceResponseFunction } from "adminforth";
import { reasonOf } from "../logSafe.js";

// The head is the network's pointer: who activated its version, why and when are that policy row's.
export const HEAD_POLICY_SQL = `
  SELECT policy.id::text AS policy_id, policy.version, policy.created_by, policy.change_reason, policy.activated_at
    FROM public.confirmation_policies AS policy
    JOIN unnest($1::uuid[], $2::bigint[]) AS head(policy_id, policy_version)
      ON policy.id = head.policy_id AND policy.version = head.policy_version`;

export const annotatePolicy: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };
  try {
    const found = await adminforth
      .resource("confirmation_policy_heads")
      .dataConnector.client.query(HEAD_POLICY_SQL, [
        rows.map((row) => String(row.policy_id)),
        rows.map((row) => String(row.policy_version)),
      ]);
    const policies = new Map<string, Record<string, unknown>>(
      found.rows.map((policy: Record<string, unknown>) => [`${policy.policy_id}/${policy.version}`, policy]),
    );
    for (const row of rows) {
      const policy = policies.get(`${row.policy_id}/${row.policy_version}`);
      row.created_by = policy?.created_by ?? null;
      row.change_reason = policy?.change_reason ?? null;
      // A string, as the console's JSON sends it: @adminforth/mcp drops a Date as an empty object.
      const activated = policy?.activated_at;
      row.activated_at = activated instanceof Date ? activated.toISOString() : (activated ?? null);
    }
  } catch (error: unknown) {
    // The head still renders; only who, why and when are missing.
    console.error(`confirmation policy read failed: ${reasonOf(error)}`);
  }
  return { ok: true };
};

export default {
  dataSource: "maindb",
  table: "confirmation_policy_heads",
  resourceId: "confirmation_policy_heads",
  label: "Confirmation Policies",
  // blockchain_id arrives as { label, pk } on paths that hydrate foreign keys, and as the raw uuid on the rest.
  recordLabel: (record) => {
    const blockchain = record.blockchain_id as { label?: string; pk?: string } | string | null;
    const name = typeof blockchain === "string" ? blockchain : (blockchain?.label ?? blockchain?.pk ?? "unknown chain");
    return `${name} · v${record.policy_version}`;
  },
  hooks: {
    list: { afterDatasourceResponse: annotatePolicy },
    show: { afterDatasourceResponse: annotatePolicy },
  },
  options: {
    allowedActions: {
      create: false,
      edit: false,
      delete: false,
    },
    defaultSort: { columnName: "created_at", direction: "desc" },
    showFieldGroups: [
      { groupName: "Active policy", columns: ["blockchain_id", "policy_version"] },
      { groupName: "Activation", columns: ["created_by", "activated_at", "change_reason"] },
      { groupName: "Record references", columns: ["policy_id", "created_at"] },
    ],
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
      name: "created_by",
      label: "Activated by",
      virtual: true,
      type: AdminForthDataTypes.STRING,
      showIn: { list: true, show: true, filter: false, create: false, edit: false },
    },
    {
      name: "change_reason",
      label: "Activation reason",
      virtual: true,
      type: AdminForthDataTypes.TEXT,
      showIn: { list: false, show: true, filter: false, create: false, edit: false },
    },
    {
      name: "activated_at",
      label: "Activated at",
      virtual: true,
      type: AdminForthDataTypes.DATETIME,
      showIn: { list: true, show: true, filter: false, create: false, edit: false },
    },
    {
      name: "created_at",
      label: "Created at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false },
    },
  ],
} as AdminForthResourceInput;
