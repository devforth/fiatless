// Run by TestAnAIClientAnswersEachRoleAsTheConsoleDoes (backend internal/schemarules) against a real schema as
// fiatless_admin: real sign-ins, a real MCP client over HTTP with an auth secret and with an OAuth sign-in, each role's
// answers compared with what the console's own API answers the same account. Outside the npm test glob: it needs that
// database. Asserts as it goes and prints MCP_RESULT with what it compared.
import assert from "node:assert/strict";
import http from "node:http";
import express from "express";
import AdminForth from "adminforth";
import YAML from "yaml";
import {
  Client,
  StreamableHTTPClientTransport,
  discoverOAuthServerInfo,
  exchangeAuthorization,
  refreshAuthorization,
  startAuthorization,
} from "@modelcontextprotocol/client";
import { totpCode } from "./twoFactor.js";
import { CONSOLE_ONLY } from "./mcp.js";

// The origin is the console's own, so the port is chosen before the console is built from it.
const port = await new Promise<number>((resolve) => {
  const probe = http.createServer().listen(0, "127.0.0.1", () => {
    const { port } = probe.address() as { port: number };
    probe.close(() => resolve(port));
  });
});
const origin = `http://127.0.0.1:${port}`;
process.env.CONSOLE_PUBLIC_ORIGIN = origin;

const { admin, CONSOLE_CATALOG_INPUT } = await import("./index.js");
const { consoleRoleStore, seedConsoleRoles, seedRoleGrants } = await import("./seedRoles.js");
const { initConsoleApi } = await import("./api/routes.js");
// The backend makes any coin it is asked for; the menu's badges read it too, so only its writes are kept.
const MADE_COIN = crypto.randomUUID();
const backendWrites: string[] = [];
const backend = http.createServer((req, res) => {
  if (req.method !== "GET") backendWrites.push(`${req.method} ${req.url}`);
  res.writeHead(201, { "content-type": "application/json" }).end(JSON.stringify({ id: MADE_COIN }));
});
await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));
const backendPort = (backend.address() as { port: number }).port;
(await import("./api/fiatless.js")).useBackend({ url: `http://127.0.0.1:${backendPort}`, key: "unused" });

(admin.config.dataSources[0] as { url: string }).url = process.env.CONSOLE_DATABASE_URL!;
await admin.discoverDatabases();
await seedConsoleRoles(consoleRoleStore(admin), seedRoleGrants(CONSOLE_CATALOG_INPUT));
const sql = admin.resource("admin_users").dataConnector.client as {
  query(text: string, values?: unknown[]): Promise<{ rows: Record<string, any>[] }>;
};
// A composed role: payouts and their cases without destinations, the audit log, and full MCP access without any write.
const AUDITOR = [
  "withdrawals:list",
  "withdrawals:show",
  "outbound_reconciliation_cases:list",
  "audit_events:list",
  "audit_events:show",
  "admin_roles:list",
  "custom:reference.read",
  "custom:mcp.full",
];
await sql.query(`INSERT INTO public.admin_roles (name, label, permissions) VALUES ('auditor', 'Auditor', $1::jsonb)`, [
  JSON.stringify(AUDITOR),
]);

// startAdminApp's chain, in its order.
const { answerFailures, parseJsonBodies } = await import("./index.js");
const app = express();
(await import("./securityHeaders.js")).initSecurityHeaders(app, admin);
(await import("./api/closedRoutes.js")).closeApiDocs(app, "/admin");
app.use((await import("./consoleAudit.js")).auditSources());
parseJsonBodies(app);
initConsoleApi(app, admin, "testnet");
admin.express.serve(app);
answerFailures(app);
await new Promise<void>((resolve) => admin.express.listen(port, "127.0.0.1", () => resolve()));
const mcpUrl = `${origin}/admin/adminapi/v1/mcp`;

type Answer = { status: number; body: any; location?: string | null };

// What a change answers when it asks for a fresh authenticator code (src/stepUp.ts).
const STEP_UP_ASKED = /active browser request context|step_up_required/;

// A browser: a cookie jar and JSON bodies, from one public address, so a code opens the two-factor plugin's window. A
// change that asks for a fresh authenticator code goes again with one, as the console's dialog sends it.
function browser(code?: () => Promise<string>) {
  const jar = new Map<string, string>();
  const send = async (
    method: string,
    path: string,
    body: unknown,
    headers: Record<string, string>,
  ): Promise<Answer> => {
    const response = await fetch(`${origin}${path}`, {
      method,
      redirect: "manual",
      headers: {
        "content-type": "application/json",
        "user-agent": "fiatless-e2e",
        "accept-language": "en",
        "x-forwarded-for": "8.8.8.8",
        cookie: [...jar].map(([name, value]) => `${name}=${value}`).join("; "),
        ...headers,
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    for (const line of response.headers.getSetCookie()) {
      const [pair] = line.split(";");
      const at = pair.indexOf("=");
      jar.set(pair.slice(0, at).trim(), pair.slice(at + 1).trim());
    }
    const text = await response.text();
    let parsed: unknown = text;
    try {
      parsed = JSON.parse(text);
    } catch {
      // not JSON
    }
    return { status: response.status, body: parsed, location: response.headers.get("location") };
  };
  return async (method: string, path: string, body?: unknown, headers: Record<string, string> = {}) => {
    const answer = await send(method, path, body, headers);
    if (!code || !STEP_UP_ASKED.test(JSON.stringify(answer.body ?? ""))) return answer;
    return send(method, path, body, {
      ...headers,
      "x-step-up": JSON.stringify({ mode: "totp", result: await code() }),
    });
  };
}
type Browser = ReturnType<typeof browser>;

const stepOf = (at: number) => Math.floor(at / 30_000);

// Each account as bootstrapAdminUser writes one, then a first sign-in: password, then its first authenticator.
async function signIn(role: string) {
  const email = `${role}@example.com`;
  const id = crypto.randomUUID();
  await sql.query(
    `INSERT INTO public.admin_users (id, email, password_hash, role, created_at) VALUES ($1, $2, $3, $4, now())`,
    [id, email, await AdminForth.Utils.generatePasswordHash("Probe-12345"), role],
  );
  let secret = "";
  let spent = 0;
  // Each code once, as the console spends them: a step after the last one used, and the next one at most.
  const code = async (): Promise<string> => {
    while (spent > stepOf(Date.now())) await new Promise((resolve) => setTimeout(resolve, 1_000));
    spent = Math.max(stepOf(Date.now()), spent + 1);
    return totpCode(secret, spent)!;
  };
  const call = browser(code);
  await call("POST", "/admin/adminapi/v1/login", { username: email, password: "Probe-12345", rememberMe: false });
  const setup = await call("POST", "/admin/adminapi/v1/plugin/twofa/initSetup", {});
  const payload = JSON.parse(
    Buffer.from(String(setup.body?.totpJWT ?? "").split(".")[1] ?? "", "base64url").toString() || "{}",
  );
  if (payload.newSecret) {
    secret = payload.newSecret;
    await call("POST", "/admin/adminapi/v1/plugin/twofa/confirmLogin", { code: await code() });
  }
  const listing = await call("GET", "/admin/adminapi/v1/mcp/auth-secrets");
  assert.equal(listing.status, 200, `${role} is not signed in: ${JSON.stringify(listing.body)}`);
  return { id, email, call, code };
}

// A secret made on the AI clients page, then the account's connections as the page lists them.
async function connect(call: Browser, name: string) {
  const made = await call("POST", "/admin/adminapi/v1/mcp/auth-secrets", { name, readOnly: false });
  assert.match(String(made.body?.secret), /^afmcp_/, `no secret for ${name}: ${JSON.stringify(made.body)}`);
  const listed = await call("GET", "/admin/adminapi/v1/mcp/auth-secrets");
  const connection = listed.body.authSecrets.find((entry: { name: string }) => entry.name === name);
  return { secret: made.body.secret as string, connection };
}

// Calls a client made on each connection, to count against its audit rows.
const made = new Map<string, number>();

async function client(token: string, connection: string, headers?: Record<string, string>) {
  const mcp = new Client({ name: "fiatless-e2e", version: "1.0.0" });
  const options = { authProvider: { token: async () => token }, requestInit: { headers } };
  await mcp.connect(new StreamableHTTPClientTransport(new URL(mcpUrl), options));
  return {
    tools: async () => (await mcp.listTools()).tools.map((tool) => tool.name).sort(),
    // The tool's answer, or { refused } when the server answers an error or no longer authenticates the client.
    async call(name: string, args: Record<string, unknown> = {}) {
      try {
        const result = (await mcp.callTool({ name, arguments: args })) as {
          content: { text: string }[];
          isError?: boolean;
        };
        const output = YAML.parse(result.content[0].text);
        // A name the connection does not offer never runs, so it leaves no row.
        if (output?.error !== `Unknown tool: ${name}`) made.set(connection, (made.get(connection) ?? 0) + 1);
        return result.isError ? { refused: output?.error ?? output } : output;
      } catch (error: unknown) {
        return { unauthenticated: String((error as Error).message ?? error) };
      }
    },
    close: () => mcp.close(),
  };
}

// The console's row as MCP gives it: no helper fields, nothing empty, times to the second.
function comparable(row: Record<string, unknown>) {
  const entries = Object.entries(row)
    .filter(([key]) => !["_label", "_clickUrl"].includes(key))
    .filter(([, value]) => {
      if (value === null || value === undefined) return false;
      if (Array.isArray(value)) return value.length > 0;
      return typeof value !== "object" || Object.keys(value).length > 0;
    })
    .map(([key, value]) => {
      const time = typeof value === "string" && /^\d{4}-\d\d-\d\dT/.test(value) ? Date.parse(value) : NaN;
      return [key, Number.isNaN(time) ? JSON.stringify(value) : Math.floor(time / 1000)];
    });
  return Object.fromEntries(entries.sort(([left], [right]) => String(left).localeCompare(String(right))));
}

const refusedOver = (answer: Answer) => answer.status >= 400 || Boolean(answer.body?.error);
const RESOURCES = admin.config.resources.map((resource) => resource.resourceId);
const LIST = { source: "list", limit: 20, offset: 0, filters: [], sort: [] };
const DESTINATION = "TConsoLiveTestPayoutDestination123";
const WRITES = ["create_record", "update_record", "delete_record", "start_custom_action", "start_custom_bulk_action"];

// What a role reads through MCP, against the console's own answer to the same account.
async function compareReads(role: string, call: Browser, mcp: Awaited<ReturnType<typeof client>>) {
  const listed = (await mcp.call("get_resources_list")) as { resources: { resourceId: string }[] };
  const visible = listed.resources.map((resource) => resource.resourceId).sort();
  const summary: Record<string, unknown> = { visible, rows: {} as Record<string, number> };
  for (const resourceId of RESOURCES) {
    // MCP first: its call's own audit row is then in both reads of the audit log.
    const answer = (await mcp.call("get_resource_data", { resourceId, ...LIST })) as Record<string, any>;
    const own = await call("POST", "/admin/adminapi/v1/get_resource_data", { resourceId, ...LIST });
    assert.equal(Boolean(answer.refused), refusedOver(own), `${role} ${resourceId}: MCP ${JSON.stringify(answer)}`);
    // A resource the console lets this role read is one get_resources_list names, and only that.
    assert.equal(visible.includes(resourceId), !refusedOver(own), `${role} ${resourceId} listing`);
    if (answer.refused) continue;
    const ours = own.body.data.map(comparable);
    const theirs = (answer.data ?? []).map(comparable);
    assert.deepEqual(theirs, ours, `${role} ${resourceId}: the rows differ`);
    assert.equal(answer.total, own.body.total, `${role} ${resourceId}: the totals differ`);
    (summary.rows as Record<string, number>)[resourceId] = ours.length;
  }

  // The dropdown into payouts, filtered by a destination: stripped for a role that may not read it, as in the console.
  const dropdown = {
    resourceId: "outbound_reconciliation_cases",
    column: "withdrawal_id",
    limit: 10,
    offset: 0,
    filters: [{ field: "destination_address", operator: "eq", value: "not-the-destination" }],
  };
  const consoleDropdown = await call("POST", "/admin/adminapi/v1/get_resource_foreign_data", dropdown);
  const mcpDropdown = (await mcp.call("get_resource_foreign_data", dropdown)) as Record<string, any>;
  assert.equal(Boolean(mcpDropdown.refused), refusedOver(consoleDropdown), `${role} dropdown refusal`);
  if (!mcpDropdown.refused) {
    assert.deepEqual(mcpDropdown.items, consoleDropdown.body.items, `${role} dropdown items`);
  }
  summary.dropdown = mcpDropdown.refused ? String(mcpDropdown.refused) : consoleDropdown.body.items.length;

  // Read bounds: 1001 filter values are refused by both; a page past 100 rows is capped by MCP.
  const wide = {
    resourceId: "withdrawals",
    ...LIST,
    filters: [{ field: "status", operator: "in", value: Array(1001).fill("queued") }],
  };
  const consoleWide = await call("POST", "/admin/adminapi/v1/get_resource_data", wide);
  const mcpWide = (await mcp.call("get_resource_data", wide)) as Record<string, any>;
  assert.equal(Boolean(mcpWide.refused), refusedOver(consoleWide), `${role} wide filter`);
  if (visible.includes("withdrawals")) {
    assert.ok(refusedOver(consoleWide), `${role}: the console read 1001 filter values`);
    const capped = (await mcp.call("get_resource_data", { resourceId: "withdrawals", ...LIST, limit: 500 })) as Record<
      string,
      any
    >;
    assert.match(String(capped.note), /limit is capped at 100 rows per call/);
    // PostgreSQL's words for a value it refuses stay in the console's log.
    const filters = [{ field: "id", operator: "eq", value: "not-a-uuid" }];
    const failed = (await mcp.call("get_resource_data", { resourceId: "withdrawals", ...LIST, filters })) as object;
    assert.deepEqual(failed, { refused: "The request failed." });
    for (const filter of [
      filters[0],
      { field: "created_at", operator: "lt", value: "+010000-01-01T00:00:00.000Z" },
      { field: "created_at", operator: "gte", value: "0000-01-01T00:00:00.000Z" },
    ]) {
      const asked = { resourceId: "withdrawals", ...LIST, filters: [filter] };
      const { status } = await call("POST", "/admin/adminapi/v1/get_resource_data", asked);
      assert.equal(status, 400, `${role} ${filter.value}`);
    }
  }
  return summary;
}

const result: Record<string, any> = { roles: {} };
const owner = await signIn("security_admin");
const accounts: Record<string, Awaited<ReturnType<typeof signIn>>> = { security_admin: owner };
for (const role of ["observer", "merchant", "operator", "auditor"]) accounts[role] = await signIn(role);

const READ_TOOLS = [
  "fetch_skill",
  "get_menu_badges",
  "get_min_max_for_columns",
  "get_resource",
  "get_resource_data",
  "get_resource_foreign_data",
  "get_resources_list",
];

for (const [role, account] of Object.entries(accounts)) {
  // A new connection reads only, whatever it asked for, and whoever its account is.
  const { secret, connection } = await connect(account.call, `${role} laptop`);
  assert.equal(connection.readOnly, true, `${role}'s new connection is not read-only`);
  const mcp = await client(secret, connection.id);
  assert.deepEqual(await mcp.tools(), READ_TOOLS, `${role}'s read-only tools`);
  for (const write of WRITES) {
    const refused = (await mcp.call(write, { resourceId: "coins", record: { code: "probe" } })) as {
      refused?: unknown;
    };
    assert.equal(refused.refused, `Unknown tool: ${write}`, `${role} ${write}`);
  }
  const summary = await compareReads(role, account.call, mcp);
  // An MCP secret is not a console session: no console door answers it.
  const door = await fetch(`${origin}/admin/api/withdrawals/access`, {
    headers: { authorization: `Bearer ${secret}` },
  });
  assert.equal(door.status, 401, `${role}: a door answered an MCP secret`);
  // And an AI client in a browser page is refused.
  const browserOrigin = await fetch(mcpUrl, {
    method: "POST",
    headers: { authorization: `Bearer ${secret}`, origin: "https://evil.example", "content-type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "tools/list" }),
  });
  assert.equal(browserOrigin.status, 403, `${role}: a browser-originated request was served`);
  result.roles[role] = { connection: connection.id, ...summary };
  await mcp.close();
}

// Premises: the comparison read rows, and withheld columns are withheld from one role and shown to another.
assert.ok(result.roles.operator.rows.withdrawals >= 1, "the operator read no payout: the comparison proves nothing");
const destinationOf = async (call: Browser) =>
  (await call("POST", "/admin/adminapi/v1/get_resource_data", { resourceId: "withdrawals", ...LIST })).body.data[0]
    ?.destination_address;
assert.equal(await destinationOf(owner.call), DESTINATION);
assert.equal(await destinationOf(accounts.operator.call), DESTINATION);
assert.equal(await destinationOf(accounts.auditor.call), undefined);

// Full access: only an account holding custom:mcp.full gets it, and only when it asks on the page.
const grant = async (account: (typeof accounts)[string], connection: string, readOnly: boolean) =>
  account.call("PATCH", "/admin/adminapi/v1/mcp/auth-secrets", { id: connection, readOnly });
const listedOf = async (account: (typeof accounts)[string], connection: string) =>
  (await account.call("GET", "/admin/adminapi/v1/mcp/auth-secrets")).body.authSecrets.find(
    (entry: { id: string }) => entry.id === connection,
  );

const operatorGrant = await grant(accounts.operator, result.roles.operator.connection, false);
assert.ok(!operatorGrant.body?.error, JSON.stringify(operatorGrant.body));
const operatorListing = await accounts.operator.call("GET", "/admin/adminapi/v1/mcp/auth-secrets");
assert.equal(operatorListing.body.serverReadOnly, true, "the operator holds custom:mcp.full");
assert.equal((await listedOf(accounts.operator, result.roles.operator.connection)).readOnly, true);

const ownerFull = await connect(owner.call, "owner desk");
assert.ok(!(await grant(owner, ownerFull.connection.id, false)).body?.error);
assert.equal((await listedOf(owner, ownerFull.connection.id)).readOnly, false);
const full = await client(ownerFull.secret, ownerFull.connection.id);
const fullTools = await full.tools();
for (const write of ["create_record", "update_record", "delete_record", "start_custom_action"]) {
  assert.ok(fullTools.includes(write), `a full connection lacks ${write}`);
}
assert.ok(!fullTools.includes("aggregate") && !fullTools.includes("assistant_home_overview"));
// Roles, accounts and their second factors change in the console only: the security admin's full connection is
// refused what the console lets the same account do.
const probeRole = { name: "mcp_probe", label: "MCP probe", permissions: ["coins:list"] };
const mcpCreate = (await full.call("create_record", { resourceId: "admin_roles", record: probeRole })) as Record<
  string,
  any
>;
const consoleCreate = await owner.call("POST", "/admin/adminapi/v1/create_record", {
  resourceId: "admin_roles",
  record: { ...probeRole, name: "http_probe", label: "HTTP probe" },
});
// The console's own create goes on with a fresh authenticator code (src/stepUp.ts).
assert.ok(!refusedOver(consoleCreate), JSON.stringify(consoleCreate.body));
assert.equal(mcpCreate.refused, CONSOLE_ONLY, JSON.stringify(mcpCreate));
const mcpAccount = (await full.call("create_record", {
  resourceId: "admin_users",
  record: { email: "attacker@attacker.invalid", role: "security_admin", password: "Attacker-password-1" },
})) as Record<string, any>;
assert.equal(mcpAccount.refused, CONSOLE_ONLY, JSON.stringify(mcpAccount));
// A price source takes a fresh authenticator code, which a client cannot give: its create is refused at that step alone.
// Nor does a right code in the client's own X-Step-Up header confirm it.
const coded = await client(ownerFull.secret, ownerFull.connection.id, {
  "x-step-up": JSON.stringify({ mode: "totp", result: await owner.code() }),
});
for (const priced of [full, coded]) {
  const answer = (await priced.call("create_record", {
    resourceId: "coins",
    record: { code: "mcp_priced", name: "MCP priced", symbol: "MCPP", rate_sources: { bitstamp: "mcpusd" } },
  })) as Record<string, any>;
  const said = JSON.stringify(answer);
  assert.match(JSON.stringify(answer.refused), STEP_UP_ASKED, `the full connection's priced coin: ${said}`);
}
// One without price sources needs none: the client is told it was made, and which it is.
const mcpCoin = await full.call("create_record", {
  resourceId: "coins",
  record: { code: "mcp_coin", name: "MCP coin", symbol: "MCPC" },
});
assert.deepEqual(mcpCoin, { ok: true, newRecordId: MADE_COIN });
assert.deepEqual(backendWrites, ["POST /api/v1/coins"], "the backend was asked for anything but the one coin");
const probes = await sql.query(
  `SELECT count(*)::int AS n FROM public.admin_roles WHERE name = 'mcp_probe'
   UNION ALL SELECT count(*)::int FROM public.admin_users WHERE email LIKE '%attacker%'
   UNION ALL SELECT count(*)::int FROM public.admin_roles WHERE name = 'http_probe'`,
);
assert.deepEqual(
  probes.rows.map((row) => row.n),
  [0, 0, 1],
  "a client made a role or an account, or the console's create with a code did not",
);

// The composed role holds the key but no write: its full connection is refused what the console refuses it.
const auditorFull = await connect(accounts.auditor.call, "auditor desk");
assert.ok(!(await grant(accounts.auditor, auditorFull.connection.id, false)).body?.error);
const auditorClient = await client(auditorFull.secret, auditorFull.connection.id);
assert.ok((await auditorClient.tools()).includes("create_record"));
const auditorRecord = { code: "auditor_probe", name: "Probe", symbol: "PRB" };
const auditorMcp = (await auditorClient.call("create_record", {
  resourceId: "coins",
  record: auditorRecord,
})) as Record<string, any>;
const auditorConsole = await accounts.auditor.call("POST", "/admin/adminapi/v1/create_record", {
  resourceId: "coins",
  record: auditorRecord,
});
assert.ok(auditorMcp.refused && refusedOver(auditorConsole), JSON.stringify([auditorMcp, auditorConsole.body]));
// Its key taken away, the same connection reads only at its next request.
await sql.query(`UPDATE public.admin_roles SET permissions = $1::jsonb WHERE name = 'auditor'`, [
  JSON.stringify(AUDITOR.filter((key) => key !== "custom:mcp.full")),
]);
assert.ok(!(await auditorClient.tools()).includes("create_record"), "a connection kept full access without the key");
await auditorClient.close();

// Every call that ran left one row, as its account, naming its connection, and read or write.
const audits = (
  await sql.query(
    `SELECT target_id, action, actor_id, metadata, request_id FROM public.audit_events
      WHERE action IN ('admin_console.mcp.read', 'admin_console.mcp.write')`,
  )
).rows;
assert.ok(
  audits.every((row) => row.request_id),
  "an MCP call's row does not name the request it came from",
);
for (const [connection, calls] of made) {
  const rows = audits.filter((row) => row.target_id === connection);
  assert.equal(rows.length, calls, `connection ${connection} made ${calls} calls and left ${rows.length} rows`);
}
const writes = audits.filter((row) => row.action === "admin_console.mcp.write");
assert.ok(
  writes.some(
    (row) =>
      row.metadata.tool === "create_record" &&
      row.metadata.resource_id === "admin_roles" &&
      row.actor_id === owner.email,
  ),
  "the security admin's create left no write row",
);
assert.ok(!JSON.stringify(audits).includes("afmcp_"), "a secret reached the audit log");
result.audit = { rows: audits.length, writes: writes.length, connections: made.size };

// A local client that signs in with OAuth and PKCE.
const CLIENT_ID = "https://client.fiatless-e2e.invalid/oauth/client.json";
const REDIRECT = "http://127.0.0.1:49152/callback";
const plugin = admin.getPluginByClassName("AdminForthMcpPlugin") as unknown as {
  externalClients: { oauth: { fetchedClients: Map<string, unknown> } };
};
// Its metadata document, as the plugin would fetch it from the client's https host.
plugin.externalClients.oauth.fetchedClients.set(CLIENT_ID, {
  client: { clientId: CLIENT_ID, clientName: "E2E client", redirectUris: [REDIRECT] },
  expiresAt: Date.now() + 600_000,
});
const info = await discoverOAuthServerInfo(mcpUrl);
assert.equal(info.authorizationServerUrl, mcpUrl);
const clientInformation = { client_id: CLIENT_ID };
async function signInWithOAuth(redirectUrl: string) {
  const started = await startAuthorization(info.authorizationServerUrl, {
    metadata: info.authorizationServerMetadata,
    clientInformation,
    redirectUrl,
    resource: mcpUrl,
    state: "e2e-state",
  });
  const authorize = await fetch(started.authorizationUrl, { redirect: "manual" });
  const consent = new URL(String(authorize.headers.get("location")), origin);
  const request = String(consent.searchParams.get("request"));
  return { ...started, consent, request };
}
// The client's browser flow as one account: its consent, and the code it redirects back with.
async function approve(account: { call: Browser }) {
  const flow = await signInWithOAuth(REDIRECT);
  const resolved = await account.call("POST", "/admin/adminapi/v1/mcp/oauth/authorization", {
    request: flow.request,
    approved: true,
    readOnly: false,
  });
  const callback = new URL(resolved.body.redirectUrl);
  assert.equal(callback.origin + callback.pathname, REDIRECT);
  assert.equal(callback.searchParams.get("state"), "e2e-state");
  // Without iss the client refuses the callback itself, and the console is never asked.
  return {
    ...flow,
    code: String(callback.searchParams.get("code")),
    iss: String(callback.searchParams.get("iss")),
  };
}
const redeem = (grant: Awaited<ReturnType<typeof approve>>, codeVerifier = grant.codeVerifier) =>
  exchangeAuthorization(info.authorizationServerUrl, {
    metadata: info.authorizationServerMetadata,
    clientInformation,
    authorizationCode: grant.code,
    codeVerifier,
    redirectUri: REDIRECT,
    resource: mcpUrl,
    iss: grant.iss,
  });
const refusalOf = (attempt: Promise<unknown>) =>
  attempt.then(
    () => "accepted",
    (error: Error) => error.message,
  );
const SPENT = /already used, or its account's connections were ended/;

// Revoked, its sessions ended, a new password, reset, deleted: each ends its connection at the next request, and no code
// issued before it makes one again.
const ended: Record<string, string> = {};
const operatorSecond = await connect(accounts.operator.call, "operator second");
const operatorMcp = await client(operatorSecond.secret, operatorSecond.connection.id);
const merchantSecret = await connect(accounts.merchant.call, "merchant second");
const observerSecret = await connect(accounts.observer.call, "observer second");
const auditorSecret = await connect(accounts.auditor.call, "auditor second");
const merchantMcp = await client(merchantSecret.secret, merchantSecret.connection.id);
const observerMcp = await client(observerSecret.secret, observerSecret.connection.id);
const auditorSecond = await client(auditorSecret.secret, auditorSecret.connection.id);
for (const live of [operatorMcp, merchantMcp, observerMcp, auditorSecond])
  assert.ok(!(await live.call("get_resources_list")).unauthenticated);

// Of each account, a code its client redeemed and one it still holds. Side by side: each waits for its own next code.
type Grant = Awaited<ReturnType<typeof approve>>;
type Tokens = Awaited<ReturnType<typeof redeem>>;
const codes: Record<string, { redeemed: Grant; held: Grant; tokens: Tokens }> = {};
await Promise.all(
  ["operator", "auditor", "merchant", "observer"].map(async (role) => {
    const redeemed = await approve(accounts[role]);
    const tokens = await redeem(redeemed);
    codes[role] = { redeemed, held: await approve(accounts[role]), tokens };
  }),
);
// And one more of the operator's, which its new password below ends.
const operatorUnused = await approve(accounts.operator);

for (const [method, body] of [
  ["PATCH", { id: "not-a-uuid", readOnly: true }],
  ["DELETE", { id: "not-a-uuid" }],
] as const) {
  const answer = await accounts.operator.call(method, "/admin/adminapi/v1/mcp/auth-secrets", body);
  assert.deepEqual([answer.status, answer.body], [404, { error: "MCP auth secret not found" }], method);
}
const operatorConnections = (await accounts.operator.call("GET", "/admin/adminapi/v1/mcp/auth-secrets")).body
  .authSecrets;
for (const entry of operatorConnections) {
  await accounts.operator.call("DELETE", "/admin/adminapi/v1/mcp/auth-secrets", { id: entry.id });
}
ended.revoked = String((await operatorMcp.call("get_resources_list")).unauthenticated);
assert.match(await refusalOf(redeem(codes.operator.redeemed)), SPENT, "a revoked connection's code made it again");
// Revoking ends that connection alone: a code of the account's that made none yet still makes its own.
const operatorHeld = await redeem(codes.operator.held);
const operatorOauth = await client(operatorHeld.access_token, "operator oauth");
const operatorPassword = await owner.call("POST", "/admin/adminapi/v1/update_record", {
  resourceId: "admin_users",
  recordId: accounts.operator.id,
  record: { password: "Another-Probe-12345" },
});
assert.ok(!refusedOver(operatorPassword), JSON.stringify(operatorPassword.body));
ended.new_password = await refusalOf(operatorOauth.tools());

// The Users page's End sessions.
const endedSessions = await owner.call("POST", "/admin/adminapi/v1/plugin/user-sessions/revoke-others", {
  userPk: accounts.auditor.id,
});
assert.equal(endedSessions.body?.ok, true, JSON.stringify(endedSessions.body));
ended.sessions_ended = String((await auditorSecond.call("get_resources_list")).unauthenticated);

const userResource = (await owner.call("POST", "/admin/adminapi/v1/get_resource", { resourceId: "admin_users" })).body
  .resource;
const reset = userResource.options.actions.find((action: { name: string }) => action.name === "Reset two-factor");
const resetAnswer = await owner.call("POST", "/admin/adminapi/v1/start_custom_action", {
  resourceId: "admin_users",
  actionId: reset.id,
  recordId: accounts.merchant.id,
});
assert.ok(!resetAnswer.body?.error, JSON.stringify(resetAnswer.body));
ended.twofa_reset = String((await merchantMcp.call("get_resources_list")).unauthenticated);

// A rotated refresh token used again ends its connection, which leaves the console's own row.
const refresh = (refreshToken: string | undefined) =>
  refreshAuthorization(info.authorizationServerUrl, {
    metadata: info.authorizationServerMetadata,
    clientInformation,
    refreshToken: String(refreshToken),
    resource: mcpUrl,
  });
const rotated = await refresh(codes.observer.tokens.refresh_token);
assert.notEqual(await refusalOf(refresh(codes.observer.tokens.refresh_token)), "accepted", "a used refresh token");
assert.notEqual(await refusalOf(client(rotated.access_token, "observer")), "accepted", "a stolen connection lives on");
const reused = await sql.query(
  `SELECT actor_id, before_state, metadata -> 'refresh_token_reused' AS reused FROM public.audit_events
    WHERE action = 'admin_console.mcp_connections.revoke' AND actor_id = 'console-mcp-expiry'`,
);
assert.deepEqual(reused.rows, [
  {
    actor_id: "console-mcp-expiry",
    before_state: { name: "E2E client", read_only: true, oauth_client_id: CLIENT_ID },
    reused: true,
  },
]);

const deleted = await owner.call("POST", "/admin/adminapi/v1/delete_record", {
  resourceId: "admin_users",
  primaryKey: accounts.observer.id,
});
assert.ok(!deleted.body?.error, JSON.stringify(deleted.body));
ended.deleted = String((await observerMcp.call("get_resources_list")).unauthenticated);
for (const [how, error] of Object.entries(ended)) assert.match(error, /401|Unauthorized|auth/i, `${how}: ${error}`);
// Whatever ended the connection, its code makes none again; nor does one approved before the account's connections ended.
for (const [role, { redeemed, held, tokens }] of Object.entries(codes)) {
  assert.match(await refusalOf(redeem(redeemed)), SPENT, `${role}'s redeemed code`);
  const refused = await refusalOf(redeem(role === "operator" ? operatorUnused : held));
  assert.match(refused, role === "observer" ? /no longer exists/ : SPENT, `${role}'s unredeemed code`);
  assert.notEqual(await refusalOf(client(tokens.access_token, role)), "accepted", `${role}'s old access token`);
}
assert.match(await refusalOf(redeem(codes.operator.held)), SPENT, "the operator's second code");
const left = (
  await sql.query(`SELECT count(*)::int AS n FROM public.mcp_connections WHERE user_id = ANY($1::uuid[])`, [
    [accounts.operator.id, accounts.merchant.id, accounts.observer.id, accounts.auditor.id],
  ])
).rows[0].n;
assert.equal(left, 0, "an ended account kept a connection");
result.ended = ended;

// The connection reads only though a security admin asked for full access; a code approved after the account ended its
// other sessions, and every connection, makes one as ever.
const others = await owner.call("POST", "/admin/adminapi/v1/plugin/user-sessions/revoke-others", {});
assert.equal(others.body?.ok, true, JSON.stringify(others.body));
await new Promise((resolve) => setTimeout(resolve, 2_000));
const flow = await approve(owner);
assert.equal(flow.consent.pathname, "/admin/mcp-authorize");
const described = await owner.call(
  "GET",
  `/admin/adminapi/v1/mcp/oauth/authorization?request=${encodeURIComponent(flow.request)}`,
);
assert.equal(described.body.serverReadOnly, true, "the consent page offered full access");
const wrongVerifier = await refusalOf(redeem(flow, `${flow.codeVerifier}x`));
assert.match(wrongVerifier, /code_verifier does not match/, "a code was redeemed without its PKCE verifier");
const tokens = await redeem(flow);
assert.equal(tokens.expires_in, 3600);
assert.match(await refusalOf(redeem(flow)), SPENT, "a code was redeemed twice");
const grantId = (await owner.call("GET", "/admin/adminapi/v1/mcp/auth-secrets")).body.authSecrets.find(
  (entry: { oauthClientId: string | null }) => entry.oauthClientId === CLIENT_ID,
);
assert.equal(grantId.readOnly, true, "an OAuth sign-in got full access");
const oauthClient = await client(tokens.access_token, grantId.id);
assert.deepEqual(await oauthClient.tools(), READ_TOOLS);
const refreshed = await refresh(tokens.refresh_token);
assert.ok(refreshed.access_token);
// A redirect the client's metadata does not list is refused before any consent.
const stray = await signInWithOAuth("http://127.0.0.1:49152/elsewhere");
const strayDescribed = await owner.call(
  "GET",
  `/admin/adminapi/v1/mcp/oauth/authorization?request=${encodeURIComponent(stray.request)}`,
);
assert.match(JSON.stringify(strayDescribed.body), /redirect_uri is not listed/);
// Revoked on the page: the access token stops at once, and the refresh token with it.
await owner.call("DELETE", "/admin/adminapi/v1/mcp/auth-secrets", { id: grantId.id });
const afterRevoke = await client(refreshed.access_token, grantId.id).then(
  () => "connected",
  (error: Error) => error.message,
);
assert.notEqual(afterRevoke, "connected", "a revoked sign-in still connects");
assert.notEqual(await refusalOf(refresh(refreshed.refresh_token)), "accepted", "a revoked refresh token");
result.oauth = { expires_in: tokens.expires_in, read_only: grantId.readOnly, revoked: afterRevoke.slice(0, 120) };

console.log("MCP_RESULT " + JSON.stringify(result));
process.exit(0);
