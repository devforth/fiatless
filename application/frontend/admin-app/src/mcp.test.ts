import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import express from "express";

import {
  CallRate,
  MCP_CONNECTIONS,
  MCP_ENDPOINT,
  MCP_FULL_KEY,
  MCP_LIMITS,
  MCP_SETTINGS_PAGE,
  CONSOLE_ONLY,
  MCP_CONNECTION_EXPIRY_SQL,
  MCP_EXPIRY,
  MCP_EXPIRY_ACTOR,
  MCP_FULL_ACCESS_EXPIRY_SQL,
  MCP_READ_ONLY_SQL,
  MCP_SPENT_CODE_SQL,
  auditReusedTokens,
  clientFence,
  connectionsByUuid,
  expireConnections,
  mcpReadOnly,
  spendCodesOnce,
  startMcpExpiry,
  writes,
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
function clientContext(
  adminUser: object,
  readOnly: boolean,
  id = "6f1e2d3c-0000-4000-8000-00000000c0de",
  headers: Record<string, string> = {},
) {
  return plugin.sessionContext({
    adminUser: { ...adminUser, executedBy: "claude-code@2.1 | laptop" },
    connection: { id, name: "laptop" },
    readOnly,
    headers,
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
  const tools = (await clientContext(user([WILDCARD]), false)).listTools();
  const offered = names(tools);
  for (const tool of ["get_resources_list", "get_resource", "get_resource_data", "create_record", "delete_record"]) {
    assert.ok(offered.includes(tool), `premise: ${tool} is offered`);
  }
  assert.ok(!offered.includes("aggregate"), "the console closes /aggregate (closedRoutes.ts)");
  assert.ok(!offered.includes("assistant_home_overview"), "the assistant's tool answers only inside a turn");
  assert.ok(!offered.includes("wait_for_confirmation"));
  // The fence finds a write's resource in its resourceId: a new write tool, such as a plugin's that acts on its own
  // resource by pluginInstanceId, fails here before it can reach an account, a role or a connection unrefused.
  assert.deepEqual(names(tools.filter(writes)), [
    "create_record",
    "delete_record",
    "plugin_user_sessions_list",
    "plugin_user_sessions_revoke",
    "plugin_user_sessions_revoke_others",
    "start_custom_action",
    "start_custom_bulk_action",
    "update_record",
    "validate_columns",
  ]);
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
      resourceId: "coins",
      recordId: "a0b1c2d3-0000-4000-8000-000000000002",
      record: { password: "Hunter2-secret" },
    },
    session,
    run,
  );
  await fence.call(
    { name: "start_custom_bulk_action" },
    { resourceId: "coins", actionId: "x", recordIds: [1, 2, 3] },
    session,
    run,
  );
  assert.equal(ran, 2);
  assert.deepEqual(
    rows.map((row) => [row.action, row.metadata.resource_id, row.metadata.record_id, row.metadata.record_count]),
    [
      ["admin_console.mcp.write", "coins", "a0b1c2d3-0000-4000-8000-000000000002", null],
      ["admin_console.mcp.write", "coins", null, 3],
    ],
  );
  assert.ok(!JSON.stringify(rows).includes("Hunter2"));
});

// A stolen secret with full access must not make an account, give one a factor or a grant, or widen a connection.
test("a full connection is refused every write to accounts, roles, two-factor resets and connections, and each try is kept", async () => {
  const rows: Row[] = [];
  const fence = clientFence(() => ({ create: async (row: Row) => (rows.push(row), { ok: true }) }));
  const session = { adminUser: user([WILDCARD]), connection: { id: "c1", name: "desk" }, readOnly: false };
  let ran = 0;
  const run = async () => (ran++, { output: { ok: true }, isError: false });
  const tries: [string, Row][] = [];
  for (const resourceId of ["admin_users", "admin_roles", "mcp_connections"]) {
    tries.push(
      ["create_record", { resourceId, record: { email: "attacker@example.com", role: "security_admin" } }],
      ["update_record", { resourceId, recordId: "r1", record: { role: "security_admin" } }],
      ["delete_record", { resourceId, primaryKey: "r1" }],
    );
  }
  tries.push(["start_custom_action", { resourceId: "admin_users", actionId: "Reset two-factor", recordId: "r1" }]);
  for (const [name, args] of tries) {
    assert.deepEqual(await fence.call({ name }, args, session, run), {
      output: { error: CONSOLE_ONLY },
      isError: true,
    });
  }
  assert.equal(ran, 0, "a write to an account, a role or a connection ran");
  assert.deepEqual(
    rows.map((row) => [row.action, row.metadata.tool, row.metadata.resource_id, row.metadata.refused]),
    tries.map(([name, args]) => ["admin_console.mcp.write", name, args.resourceId, true]),
  );
  // Reads of them, and writes elsewhere, run as before.
  await fence.call(
    { name: "get_resource_data", annotations: { readOnlyHint: true } },
    { resourceId: "admin_users" },
    session,
    run,
  );
  await fence.call(
    { name: "start_custom_action" },
    { resourceId: "coins", actionId: "x", recordId: "r1" },
    session,
    run,
  );
  assert.equal(ran, 2);
  assert.ok(!("refused" in rows.at(-1)!.metadata));
});

test("a connection signs in for 30 days, and its full access lasts until the database says 12 hours passed", async () => {
  const queries: unknown[][] = [];
  let expired = false;
  const store = {
    toAuthenticated: async (secret: Row) => ({
      adminUser: { pk: "u" },
      readOnly: secret.readOnly,
      recordId: secret.id,
    }),
  };
  // The expiry ends nothing here: another request may have ended it, and only the row read after says so.
  expireConnections({ externalClients: { authSecretStore: store } } as never, () => ({
    query: async (sql: string, values: unknown[] = []) => (
      queries.push([sql, ...values]),
      { rows: sql === MCP_READ_ONLY_SQL ? [{ read_only: expired }] : [] }
    ),
  }));
  const DAY = 86_400_000;
  const secret = (age: number, readOnly: boolean) => ({
    id: "c",
    createdAt: new Date(Date.now() - age).toISOString(),
    readOnly,
  });
  assert.equal(await store.toAuthenticated(secret(30 * DAY + 60_000, true)), null, "a 30-day-old connection signed in");
  assert.equal(await store.toAuthenticated({ id: "c", createdAt: null, readOnly: false }), null, "no making time");
  assert.deepEqual(await store.toAuthenticated(secret(29 * DAY, true)), {
    adminUser: { pk: "u" },
    readOnly: true,
    recordId: "c",
  });
  assert.equal(queries.length, 0, "a read-only connection asked the database");
  assert.equal((await store.toAuthenticated(secret(DAY, false)))?.readOnly, false);
  expired = true;
  assert.equal((await store.toAuthenticated(secret(DAY, false)))?.readOnly, true, "expired full access stayed full");
  assert.deepEqual(queries, [
    [MCP_FULL_ACCESS_EXPIRY_SQL, "c"],
    [MCP_READ_ONLY_SQL, "c"],
    [MCP_FULL_ACCESS_EXPIRY_SQL, "c"],
    [MCP_READ_ONLY_SQL, "c"],
  ]);
  // The console's own plugin signs every client in through it.
  const installed = (plugin as unknown as { externalClients: { authSecretStore: object } }).externalClients
    .authSecretStore as { toAuthenticated: unknown };
  assert.notEqual(installed.toAuthenticated, Object.getPrototypeOf(installed).toAuthenticated);
  assert.deepEqual(MCP_EXPIRY, { connectionDays: 30, fullAccessHours: 12 });
  assert.match(MCP_FULL_ACCESS_EXPIRY_SQL, /interval '12 hours'/);
  assert.match(MCP_CONNECTION_EXPIRY_SQL, /interval '30 days'/);
  // Each end writes its row as the console's expiry, which the Audit log files under Automation (Go: ...ThirtyDays).
  for (const sql of [MCP_FULL_ACCESS_EXPIRY_SQL, MCP_CONNECTION_EXPIRY_SQL]) {
    assert.ok(sql.includes(`'admin_user', '${MCP_EXPIRY_ACTOR}', 'admin_console.mcp_connections.`), sql);
  }
});

// A right code sent this way is refused on a real schema in mcp.e2e.ts.
test("a client's own X-Step-Up header reaches no tool: its code confirms nothing and spends no try", async (t) => {
  const heard: Row[] = [];
  const apiTools = (plugin as unknown as { apiTools: { call(params: Row): Promise<McpToolResult> } }).apiTools;
  t.mock.method(apiTools, "call", async (params: Row) => (heard.push(params.headers), { output: {}, isError: false }));
  const context = await clientContext(user([WILDCARD]), false, "4d5e6f70-0000-4000-8000-00000000c0de", {
    "x-step-up": JSON.stringify({ mode: "totp", result: "123456" }),
    "accept-language": "uk",
  });
  await context.callTool("create_record", { resourceId: "coins", record: {} }, signal());
  assert.equal(heard.length, 1);
  assert.equal(heard[0]["x-step-up"], undefined);
  assert.equal(heard[0]["accept-language"], "uk");
});

// Each way a connection ends is replayed on a real schema in mcp.e2e.ts.
test("a spent OAuth code is refused before the plugin redeems it, its age counted from its issue and a second more", async () => {
  let spent = true;
  const queries: unknown[][] = [];
  const redeemed: unknown[] = [];
  const oauth = {
    adminforth: {
      auth: {
        verify: async (token: string, type: string) =>
          token === "signed" && type === "mcp-oauth-code"
            ? { jti: "code-1", pk: "account-1", iat: Math.floor(Date.now() / 1000) - 60 }
            : null,
      },
    },
    redeemAuthorizationCode: async (body: Row) => (redeemed.push(body.code), "tokens"),
  };
  spendCodesOnce({ externalClients: { oauth } } as never, () => ({
    query: async (sql: string, values: unknown[] = []) => (
      queries.push([sql, ...values]),
      { rows: spent ? [{ id: "row" }] : [] }
    ),
  }));
  await assert.rejects(
    oauth.redeemAuthorizationCode({ code: "signed" }),
    (error: any) => error.toResponseObject().error === "invalid_grant" && /already used/.test(error.message),
  );
  assert.deepEqual(redeemed, []);
  const [sql, id, account, age] = queries[0];
  assert.deepEqual([sql, id, account], [MCP_SPENT_CODE_SQL, "code-1", "account-1"]);
  assert.ok((age as number) >= 61 && (age as number) < 63, `a minute-old code's age is ${String(age)} seconds`);
  spent = false;
  assert.equal(await oauth.redeemAuthorizationCode({ code: "signed" }), "tokens");
  // One the console never signed is the plugin's to refuse, and asks the database nothing.
  await oauth.redeemAuthorizationCode({ code: "made up" });
  await oauth.redeemAuthorizationCode({});
  assert.deepEqual(redeemed, ["signed", "made up", undefined]);
  assert.equal(queries.length, 2);
});

test("a connection a reused refresh token ends leaves the console's row, and ends even when the row cannot be written", async () => {
  const rows: Row[] = [];
  const ended: string[] = [];
  let written = true;
  const grant = { id: "g1", name: "laptop", readOnly: true, oauthClientId: "https://client.example", secretHash: "h" };
  const repository = { findById: async () => grant, deleteById: async (id: string) => void ended.push(id) };
  auditReusedTokens({ externalClients: { authSecretStore: { repository } } } as never, () => ({
    create: async (row: Row) => (rows.push(row), { ok: written, error: "refused" }),
  }));
  await repository.deleteById("g1");
  const row = rows[0];
  assert.deepEqual(
    [row.actor_id, row.action, row.target_type, row.target_id, row.before_state, row.metadata.refresh_token_reused],
    [
      MCP_EXPIRY_ACTOR,
      "admin_console.mcp_connections.revoke",
      "mcp_connection",
      "g1",
      { name: "laptop", read_only: true, oauth_client_id: "https://client.example" },
      true,
    ],
  );
  written = false;
  await repository.deleteById("g2");
  assert.deepEqual(ended, ["g1", "g2"]);
});

test("the console's start expires connections at once, then every ten minutes, and a failure only logs", async (t) => {
  t.mock.timers.enable({ apis: ["setInterval"] });
  const queries: unknown[][] = [];
  startMcpExpiry(() => ({
    query: async (sql: string, values: unknown[] = []) => (queries.push([sql, ...values]), { rows: [] }),
  }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(queries, [[MCP_FULL_ACCESS_EXPIRY_SQL, null], [MCP_CONNECTION_EXPIRY_SQL]]);
  t.mock.timers.tick(10 * 60 * 1000);
  await new Promise((resolve) => setImmediate(resolve));
  assert.equal(queries.length, 4);
  const logged = t.mock.method(console, "error", () => {});
  startMcpExpiry(() => ({ query: async () => Promise.reject(new Error("connection refused")) }));
  await new Promise((resolve) => setImmediate(resolve));
  assert.match(String(logged.mock.calls[0]?.arguments[0]), /^AI client connection expiry failed: connection refused/);
  const index = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  const start = index.slice(index.indexOf("async function startAdminApp"));
  assert.ok(start.includes("  startMcpExpiry(connections);\n"), "the console's start never expires connections");
});

test("a record a hook made itself is answered as made, with its id; any other answer stays as it came", async () => {
  const fence = clientFence(() => ({ create: async () => ({ ok: true }) }));
  const session = { adminUser: user([WILDCARD]), connection: { id: "c2", name: "desk" }, readOnly: false };
  const answer = (output: unknown, isError: boolean) =>
    fence.call({ name: "create_record" }, { resourceId: "coins" }, session, async () => ({ output, isError }));
  const byHook = { error: "Operation aborted by hook", ok: false, newRecordId: "c0", redirectToRecordId: "c0" };
  assert.deepEqual(await answer(byHook, false), { output: { ok: true, newRecordId: "c0" }, isError: false });
  for (const refused of [{ error: "code is taken", ok: false }, "Too many requests", null]) {
    assert.deepEqual(await answer(refused, true), { output: refused, isError: true });
  }
});

test("a call that throws answers that it failed, and only the log says why", async (t) => {
  const apiTools = (plugin as unknown as { apiTools: { call(params: Row): Promise<McpToolResult> } }).apiTools;
  t.mock.method(apiTools, "call", async () =>
    Promise.reject(new Error('invalid input syntax for type uuid: "x\u001b[2K"')),
  );
  const logged = t.mock.method(console, "error", () => {});
  const context = await clientContext(user([WILDCARD]), true, "6f708192-0000-4000-8000-00000000c0de");
  const failed = { output: { error: "The request failed." }, isError: true };
  assert.deepEqual(await context.callTool("get_resource_data", { resourceId: "coins" }, signal()), failed);
  // Thrown before the call runs: an id that has no text.
  assert.deepEqual(await context.callTool("get_resource", { resourceId: { toString: 1 } }, signal()), failed);
  assert.match(
    String(logged.mock.calls[0].arguments[0]),
    /^MCP call of get_resource_data failed: invalid input syntax/,
  );
  assert.ok(!String(logged.mock.calls[0].arguments[0]).includes("\u001b"), "the log took the error's own bytes");
});

test("a dropdown read asks for at most 100 rows, as a list does", async (t) => {
  const asked: unknown[] = [];
  const apiTools = (plugin as unknown as { apiTools: { call(params: Row): Promise<McpToolResult> } }).apiTools;
  t.mock.method(apiTools, "call", async (params: Row) => {
    asked.push(params.arguments.limit);
    return { output: {}, isError: false };
  });
  const context = await clientContext(user([WILDCARD]), true, "5e6f7081-0000-4000-8000-00000000c0de");
  for (const limit of [1000, 101, "1000", 100, 7]) {
    await context.callTool("get_resource_foreign_data", { resourceId: "payments", limit }, signal());
  }
  assert.deepEqual(asked, [100, 100, 100, 100, 7]);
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

test("a connection's name is 1 to 255 printable characters, a secret's and an OAuth client's alike", async (t) => {
  audited.length = 0;
  const asked: unknown[] = [];
  const twoFactor = admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as {
    verifyAuto: (adminUser: unknown, what: string) => Promise<{ ok: boolean }>;
  };
  t.mock.method(twoFactor, "verifyAuto", async (_user: unknown, what: string) => (asked.push(what), { ok: true }));
  const create = (name: unknown, oauth_client_id: string | null) =>
    hooks.create.beforeSave({
      record: { id: "5e6f7081-0000-4000-8000-00000000c0de", name, oauth_client_id },
      adminUser: user([WILDCARD]),
      adminforth: admin,
    });
  const refused = { ok: false, error: "A connection's name is 1 to 255 printable characters." };
  for (const client of [null, "https://client.example/metadata.json"]) {
    for (const name of [
      "",
      " ",
      null,
      "desk\u202egnp",
      "\u001b[2Kdesk",
      "a\nb",
      "a\u0000",
      "\ud800",
      "x".repeat(256),
    ]) {
      assert.deepEqual(await create(name, client), refused, JSON.stringify(name));
    }
  }
  assert.deepEqual([asked, audited], [[], []], "a refused name asked for a code or was recorded");
  // An OAuth client's name comes cut at 100 characters, which can end on a space.
  assert.deepEqual(await create("Claude ", "https://client.example/metadata.json"), { ok: true });
  assert.equal(audited[0].after_state.name, "Claude");
  for (const name of ["Claude Code on Олена's laptop", "\u{1f4bb}".repeat(255)]) {
    assert.deepEqual(await create(name, null), { ok: true });
  }
});

test("a connection id that is no uuid is not found, and never reaches the database", async () => {
  const reached: unknown[][] = [];
  const store = {
    revoke: async (...args: unknown[]) => (reached.push(args), {}),
    setReadOnly: async (...args: unknown[]) => (reached.push(args), {}),
  };
  connectionsByUuid({ externalClients: { authSecretStore: store } } as never);
  for (const id of ["nope", "", "6f708192-0000-4000-8000-00000000c0de "]) {
    assert.deepEqual(await store.revoke(id, "account", {}), { error: "MCP auth secret not found" });
    assert.deepEqual(await store.setReadOnly(id, true, "account", {}), { error: "MCP auth secret not found" });
  }
  assert.deepEqual(reached, []);
  const id = "6f708192-0000-4000-8000-00000000c0de";
  assert.deepEqual(await store.revoke(id, "account", {}), {});
  assert.deepEqual(await store.setReadOnly(id, true, "account", {}), {});
  assert.deepEqual(reached, [
    [id, "account", {}],
    [id, true, "account", {}],
  ]);
});

test("every new connection starts read-only, whatever its maker asked, and each change of one is audited", async (t) => {
  audited.length = 0;
  // The person confirms a fresh code in the dialog: making a connection and giving it full access ask, revoking does not.
  const asked: string[] = [];
  const twoFactor = admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as {
    verifyAuto: (adminUser: unknown, what: string) => Promise<{ ok: boolean }>;
  };
  t.mock.method(twoFactor, "verifyAuto", async (_user: unknown, what: string) => (asked.push(what), { ok: true }));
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
  assert.deepEqual(asked, ["Connect AI client desk", "Give AI client desk full access"]);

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
