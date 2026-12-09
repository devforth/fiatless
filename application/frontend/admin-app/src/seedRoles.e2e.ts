// Run by TestAnEmptiedSeededRoleStaysEmptyAcrossAConsoleRestart (backend internal/schemaupgrade) against a real
// schema, connected as fiatless_admin. Outside the npm test glob on purpose: it needs that database.
import { AdminForthFilterOperators } from "adminforth";
import { consoleRoleStore, seedConsoleRoles, seedRoleGrants } from "./seedRoles.js";

const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
(admin.config.dataSources[0] as { url: string }).url = process.env.CONSOLE_DATABASE_URL!;
await admin.discoverDatabases();

// startAdminApp's seeding.
const boot = () => seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));

const client = admin.resource("admin_roles").dataConnector.client as {
  query(sql: string, values?: unknown[]): Promise<{ rows: Record<string, unknown>[] }>;
};
const role = async (name: string) =>
  (await client.query(`SELECT label, permissions FROM public.admin_roles WHERE name = $1`, [name])).rows[0] ?? null;
const audits = async (name: string) =>
  (
    await client.query(
      `SELECT action, actor_id FROM public.audit_events
      WHERE target_type = 'admin_role' AND target_id = $1 ORDER BY occurred_at, created_at`,
      [name],
    )
  ).rows;

const first = await boot();
const operatorAfterFirst = await role("operator");

const OWNER = "11111111-1111-4111-8111-111111111111";
await admin
  .resource("admin_users")
  .create({ id: OWNER, email: "owner@example.com", password_hash: "x", role: "security_admin" } as never);
await admin.resource("admin_users").create({
  id: "22222222-2222-4222-8222-222222222222",
  email: "ops@example.com",
  password_hash: "x",
  role: "operator",
} as never);

// A security admin empties three roles through the roles editor's own save path.
const resource = admin.config.resources.find((candidate) => candidate.resourceId === "admin_roles")!;
const adminUser = {
  pk: OWNER,
  username: "owner@example.com",
  dbUser: { id: OWNER, email: "owner@example.com", role: "security_admin" },
  permissions: ["*"],
};
const empty = async (name: string) => {
  const oldRecord = await admin
    .resource("admin_roles")
    .get([{ field: "name", operator: AdminForthFilterOperators.EQ, value: name }]);
  const result = await admin.updateResourceRecord({
    resource,
    recordId: name,
    oldRecord,
    updates: { permissions: [] },
    adminUser,
  } as never);
  return (result as { error?: unknown }).error ?? null;
};
const edits = [await empty("operator"), await empty("merchant"), await empty("observer")];

const restart = await boot();

console.log(
  "SEED_ROLES_RESULT " +
    JSON.stringify({
      first,
      operatorAfterFirst,
      edits,
      restart,
      operator: await role("operator"),
      merchant: await role("merchant"),
      observer: await role("observer"),
      operatorAudits: await audits("operator"),
      merchantAudits: await audits("merchant"),
      observerAudits: await audits("observer"),
    }),
);
process.exit(0);
