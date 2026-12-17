import test from "node:test";
import assert from "node:assert/strict";
import express from "express";

import {
  CallRate,
  MCP_CONNECTIONS,
  MCP_ENDPOINT,
  MCP_FULL_KEY,
  MCP_LIMITS,
  MCP_SETTINGS_PAGE,
  clientFence,
  mcpReadOnly,
  type McpToolResult,
} from "./mcp.js";
import { sessionWithFactor } from "./twoFactor.js";
import { DOORS, WILDCARD, catalogKeys } from "./permissions.js";
import { seedRoleGrants } from "./seedRoles.js";
import { MCP_FULL_KEY as PAGE_FULL_KEY } from "../custom/shared/aiClients.js";
import connections from "./resources/mcp_connections.js";

type Row = Record<string, any>;

// Each test file runs in its own process: the console is imported once, its audit log kept here.
const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
admin.express.serve(express());
const audited: Row[] = [];
let refuseAudit = false;
const sink = {
  async create(row: Row) {
    if (refuseAudit) return { ok: false, error: "permission denied for table audit_events" };
    audited.push(row);
    return { ok: true };
  },
};
const real = admin.resource.bind(admin);
Object.assign(admin, { resource: (id: string) => (id === "audit_events" ? sink : real(id)) });

const plugin = admin.getPluginByClassName("AdminForthMcpPlugin") as unknown as {
  options: Record<string, unknown>;
  sessionContext(session: object): Promise<{
    listTools(): { name: string; annotations?: { readOnlyHint?: boolean } }[];
    callTool(name: string, args: unknown, signal: AbortSignal): Promise<McpToolResult>;
  }>;
  externalClients: { oauth: { serverReadOnly: (adminUser: unknown) => Promise<boolean> } };
};

const user = (permissions: string[], email = "ops@example.com") => ({
  pk: "a0b1c2d3-0000-4000-8000-000000000001",
  dbUser: { id: "a0b1c2d3-0000-4000-8000-000000000001", email, role: "operator" },
  permissions,
});

// A client's connection as the plugin opens one for an HTTP request (its handleMcpRequest).
function clientContext(adminUser: object, readOnly: boolean, id = "6f1e2d3c-0000-4000-8000-00000000c0de") {
  return plugin.sessionContext({
    adminUser: { ...adminUser, executedBy: "claude-code@2.1 | laptop" },
    connection: { id, name: "laptop" },
    readOnly,
    headers: {},
    requestUrl: "/admin/adminapi/v1/mcp",
    adminPanelOrigin: "http://localhost:3500",
  });
}

const names = (tools: { name: string }[]) => tools.map((tool) => tool.name).sort();
// The MCP server hands each call its request's signal.
const signal = () => new AbortController().signal;

test("the plugin serves AI clients over HTTP, read-only without custom:mcp.full, with no step-up confirmations", () => {
  assert.notEqual(plugin.options.internalOnly, true);
  assert.equal(plugin.options.adminPanelOrigin, "http://localhost:3500");
  assert.equal(plugin.options.adminPanelConfirmation, false);
  assert.deepEqual(plugin.options.authSecretResource, MCP_CONNECTIONS);
  assert.deepEqual(plugin.options.pageSize, MCP_LIMITS.pageSize);
  assert.equal(plugin.options.toolCallsPerRequest, MCP_LIMITS.toolCallsPerRequest);
  assert.equal(plugin.options.toolTimeoutMs, MCP_LIMITS.toolTimeoutMs);
  assert.equal(plugin.options.readOnly, mcpReadOnly);
  assert.equal(mcpReadOnly({ adminUser: user(["withdrawals:list", "admin_users:edit"]) }), true);
  assert.equal(mcpReadOnly({ adminUser: user([MCP_FULL_KEY]) }), false);
  assert.equal(mcpReadOnly({ adminUser: user([WILDCARD]) }), false);
  assert.equal(mcpReadOnly({ adminUser: {} }), true);
});

test("the key is a high-risk door only * reaches, spelled the same for the AI clients page", () => {
  assert.equal(MCP_FULL_KEY, "custom:mcp.full");
  assert.equal(PAGE_FULL_KEY, MCP_FULL_KEY);
  assert.equal(DOORS.find((door) => door.door === "mcp.full")?.risk, "high");
  assert.ok(catalogKeys(CONSOLE_CATALOG_INPUT).has(MCP_FULL_KEY));
  for (const role of seedRoleGrants(CONSOLE_CATALOG_INPUT)) {
    assert.ok(!role.permissions.includes(MCP_FULL_KEY), `${role.name} holds ${MCP_FULL_KEY}`);
  }
  // The connections table is the plugin's store: no grant reaches it as a resource.
  assert.ok(![...catalogKeys(CONSOLE_CATALOG_INPUT)].some((key) => key.startsWith("mcp_connections:")));
});

test("the console's AI clients page replaces the plugin's, and OAuth sign-ins read only", async () => {
  const pages = admin.config.auth?.userMenuSettingsPages ?? [];
  assert.deepEqual(
    pages.filter((page) => page.slug === "mcp").map((page) => page.component),
    [MCP_SETTINGS_PAGE.component],
  );
  assert.ok(!pages.some((page) => page.component.includes("McpSettings.vue")), "the plugin's own page is registered");
  assert.equal(await plugin.externalClients.oauth.serverReadOnly(user([WILDCARD])), true);
});

test("a full connection offers the console's tools but those it closes, and the assistant's own", async () => {
  const offered = names((await clientContext(user([WILDCARD]), false)).listTools());
  for (const tool of ["get_resources_list", "get_resource", "get_resource_data", "create_record", "delete_record"]) {
    assert.ok(offered.includes(tool), `premise: ${tool} is offered`);
  }
  assert.ok(!offered.includes("aggregate"), "the console closes /aggregate (closedRoutes.ts)");
  assert.ok(!offered.includes("assistant_home_overview"), "the assistant's tool answers only inside a turn");
  assert.ok(!offered.includes("wait_for_confirmation"));
});

test("a read-only connection, or an account without the key, offers reads alone and refuses every write", async () => {
  for (const [adminUser, readOnly] of [
    [user([WILDCARD]), true],
    [user(["coins:list", "coins:create", "admin_users:edit"]), false],
  ] as const) {
    const context = await clientContext(adminUser, readOnly);
    const tools = context.listTools();
    assert.ok(tools.length > 2, "premise: reads are offered");
    for (const tool of tools) {
      assert.ok(tool.annotations?.readOnlyHint === true || tool.name === "fetch_skill", `${tool.name} writes`);
    }
    audited.length = 0;
    for (const write of [
      "create_record",
      "update_record",
      "delete_record",
      "start_custom_action",
      "validate_columns",
    ]) {
      const result = await context.callTool(write, { resourceId: "coins", record: { code: "x" } }, signal());
      assert.deepEqual(result, { output: { error: `Unknown tool: ${write}` }, isError: true }, write);
    }
    assert.equal(audited.length, 0, "a refused name ran far enough to be recorded");
  }
});

test("every call is recorded as its account first, naming the connection, the tool and read or write", async () => {
  audited.length = 0;
  const context = await clientContext(
    user([WILDCARD], "owner@example.com"),
    false,
    "1a2b3c4d-0000-4000-8000-00000000c0de",
  );
  const listed = await context.callTool("get_resources_list", {}, signal());
  assert.equal(listed.isError, false);
  const skill = await context.callTool("fetch_skill", { skillName: "fetch-data" }, signal());
  assert.equal(skill.isError, false);
  assert.equal(audited.length, 2);
  assert.deepEqual(
    audited.map((row) => [row.action, row.actor_id, row.target_type, row.target_id, row.metadata.tool]),
    [
      [
        "admin_console.mcp.read",
        "owner@example.com",
        "mcp_connection",
        "1a2b3c4d-0000-4000-8000-00000000c0de",
        "get_resources_list",
      ],
      [
        "admin_console.mcp.read",
        "owner@example.com",
        "mcp_connection",
        "1a2b3c4d-0000-4000-8000-00000000c0de",
        "fetch_skill",
      ],
    ],
  );
  assert.deepEqual(audited[0].metadata, {
    tool: "get_resources_list",
    connection: "laptop",
    executed_by: "claude-code@2.1 | laptop",
    access: "full",
    resource_id: null,
    record_id: null,
    action_id: null,
    record_count: null,
    actor_role: "operator",
    actor_account_id: "a0b1c2d3-0000-4000-8000-000000000001",
  });
});

test("a write is recorded as a write, with names and ids and never a value it sends", async () => {
  const rows: Row[] = [];
  const fence = clientFence(() => ({ create: async (row: Row) => (rows.push(row), { ok: true }) }));
  const session = {
    adminUser: user([WILDCARD]),
    connection: { id: "c0", name: "desk" },
    readOnly: false,
  };
  let ran = 0;
  const run = async () => (ran++, { output: { ok: true }, isError: false });
  await fence.call(
    { name: "update_record", annotations: {} },
    {
      resourceId: "admin_users",
      recordId: "a0b1c2d3-0000-4000-8000-000000000002",
      record: { password: "Hunter2-secret" },
    },
    session,
    run,
  );
  await fence.call(
    { name: "start_custom_bulk_action" },
    { resourceId: "admin_users", actionId: "x", recordIds: [1, 2, 3] },
    session,
    run,
  );
  assert.equal(ran, 2);
  assert.deepEqual(
    rows.map((row) => [row.action, row.metadata.resource_id, row.metadata.record_id, row.metadata.record_count]),
    [
      ["admin_console.mcp.write", "admin_users", "a0b1c2d3-0000-4000-8000-000000000002", null],
      ["admin_console.mcp.write", "admin_users", null, 3],
    ],
  );
  assert.ok(!JSON.stringify(rows).includes("Hunter2"));
});

test("a call whose row cannot be written does not run", async () => {
  refuseAudit = true;
  try {
    const context = await clientContext(user([WILDCARD]), false, "2b3c4d5e-0000-4000-8000-00000000c0de");
    const result = await context.callTool("get_resources_list", {}, signal());
    assert.equal(result.isError, true);
    assert.ok(!JSON.stringify(result.output).includes("resources"), "the read ran unrecorded");
  } finally {
    refuseAudit = false;
  }
});

test("a connection makes at most 30 calls a minute; a refused call writes no row", async () => {
  const rows: Row[] = [];
  const fence = clientFence(() => ({ create: async (row: Row) => (rows.push(row), { ok: true }) }));
  const session = (id: string) => ({ adminUser: user([WILDCARD]), connection: { id, name: id }, readOnly: true });
  const tool = { name: "get_resource", annotations: { readOnlyHint: true } };
  const run = async () => ({ output: {}, isError: false });
  for (let call = 0; call < MCP_LIMITS.callsPerMinute; call += 1) {
    assert.equal((await fence.call(tool, {}, session("busy"), run)).isError, false, `call ${call + 1}`);
  }
  const over = await fence.call(tool, {}, session("busy"), run);
  assert.equal(over.isError, true);
  assert.match(JSON.stringify(over.output), /30 calls in the last minute/);
  assert.equal(rows.length, MCP_LIMITS.callsPerMinute);
  // Another connection of the same account keeps its own count.
  assert.equal((await fence.call(tool, {}, session("other"), run)).isError, false);
  assert.equal(MCP_LIMITS.callsPerMinute, 30);
});

test("a connection's count frees as its minute passes, and an idle one is forgotten", () => {
  const rate = new CallRate(2);
  assert.equal(rate.take("c", 0), true);
  assert.equal(rate.take("c", 1_000), true);
  assert.equal(rate.take("c", 59_999), false);
  assert.equal(rate.take("c", 60_000), true);
  assert.equal(rate.take("c", 61_000), true);
  assert.equal(rate.take("c", 61_500), false);
  const calls = (rate as unknown as { calls: Map<string, number[]> }).calls;
  assert.equal(calls.size, 1);
  rate.take("c", 10 * 60_000);
  rate.take("d", 10 * 60_000);
  assert.deepEqual([...calls.keys()].sort(), ["c", "d"]);

  // Past the bound, a count whose minute is empty goes; one still counting stays, its limit with it.
  const bounded = new CallRate(1, 3);
  const kept = (bounded as unknown as { calls: Map<string, number[]> }).calls;
  for (const id of ["a", "b", "c"]) bounded.take(id, 0);
  assert.equal(bounded.take("busy", 60_000), true);
  assert.deepEqual([...kept.keys()], ["busy"]);
  assert.equal(bounded.take("busy", 60_001), false);
});

// A client's request carries its connection, not a session; every other request still needs one, and every one a factor.
test("a session is needed everywhere but at the MCP endpoint, and a second factor on record everywhere", async () => {
  const enrolled = { pk: "u1", dbUser: { twofa_secret: "JBSWY3DPEHPK3PXP" } };
  const at = (requestUrl: string, adminUser: object = enrolled) =>
    sessionWithFactor({ adminUser, extra: { requestUrl } });
  assert.deepEqual(await at("/admin/adminapi/v1/mcp"), { allowed: true });
  assert.deepEqual(await at("/admin/adminapi/v1/mcp?trace=1"), { allowed: true });
  assert.equal(MCP_ENDPOINT, "/admin/adminapi/v1/mcp");
  for (const url of [
    "/admin/adminapi/v1/get_resource_data",
    "/admin/adminapi/v1/mcp/auth-secrets",
    "/admin/adminapi/v1/MCP",
    "/admin/adminapi/v1/mcp/oauth/token",
    "/admin/api/withdrawals/access",
  ]) {
    assert.equal((await at(url)).allowed, false, url);
  }
  assert.equal((await sessionWithFactor({ adminUser: enrolled })).allowed, false);
  assert.equal((await at("/admin/adminapi/v1/mcp", { pk: "u1", dbUser: { twofa_secret: null } })).allowed, false);
  assert.equal((await at("/admin/adminapi/v1/mcp", {})).allowed, false);
  assert.deepEqual(
    await sessionWithFactor({ adminUser: { ...enrolled, sessionId: "s1" }, extra: { requestUrl: "/admin/x" } }),
    { allowed: true },
  );
  assert.ok((admin.config.auth?.adminUserAuthorize as unknown[]).includes(sessionWithFactor));
});

type Hooks = Record<
  string,
  { beforeSave: (input: Record<string, unknown>) => Promise<{ ok: boolean; error?: string }> }
>;
const hooks = (connections as unknown as { hooks: Hooks }).hooks;

test("every new connection starts read-only, whatever its maker asked, and each change of one is audited", async () => {
  audited.length = 0;
  const record = {
    id: "3c4d5e6f-0000-4000-8000-00000000c0de",
    name: "desk",
    read_only: false,
    secret_hash: "f".repeat(64),
  };
  assert.deepEqual(await hooks.create.beforeSave({ record, adminUser: user([WILDCARD]), adminforth: admin }), {
    ok: true,
  });
  assert.equal(record.read_only, true);
  await hooks.edit.beforeSave({
    oldRecord: { ...record, read_only: true },
    updates: { read_only: false },
    adminUser: user([WILDCARD]),
    adminforth: admin,
  });
  await hooks.delete.beforeSave({ record, adminUser: user([WILDCARD]), adminforth: admin });
  assert.deepEqual(
    audited.map((row) => [row.action, row.target_type, row.target_id]),
    [
      ["admin_console.mcp_connections.create", "mcp_connection", record.id],
      ["admin_console.mcp_connections.access", "mcp_connection", record.id],
      ["admin_console.mcp_connections.revoke", "mcp_connection", record.id],
    ],
  );
  assert.deepEqual(audited[1].after_state, { read_only: false });
  assert.ok(!JSON.stringify(audited).includes("f".repeat(64)), "the secret's hash reached the audit log");

  refuseAudit = true;
  try {
    const refused = await hooks.edit.beforeSave({
      oldRecord: { ...record, read_only: true },
      updates: { read_only: false },
      adminUser: user([WILDCARD]),
      adminforth: admin,
    });
    assert.equal(refused.ok, false, "full access was given unrecorded");
  } finally {
    refuseAudit = false;
  }
});
