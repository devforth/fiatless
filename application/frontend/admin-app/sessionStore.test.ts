import test, { type TestContext } from "node:test";
import assert from "node:assert/strict";
import { once } from "node:events";
import type { AddressInfo } from "node:net";
import express from "express";
import type { AdminUser } from "adminforth";
import UserSessionsPlugin from "@adminforth/user-sessions";

import {
  PgKeyValueAdapter,
  SESSION_COLLECTION,
  SESSION_SQL,
  SESSIONS_DOOR,
  clientIpHeaderOf,
  type SqlClient,
} from "./sessionStore.js";
import { DOORS, WILDCARD, can } from "./permissions.js";
import { seedRoleGrants } from "./seedRoles.js";

// AdminForth reads it once, when index.js builds the console; nothing imports index.js before this line runs.
process.env.ADMINFORTH_CLIENT_IP_HEADER = " X-Console-Client ";
process.env.ADMINFORTH_SECRET = "sessions-test-secret";

type Row = Record<string, unknown>;

// SESSION_SQL on a Map; the Go suite runs the same statements against Postgres.
function sessionTable() {
  const rows = new Map<string, { value: string; revoked: boolean }>();
  const log: string[] = [];
  const client: SqlClient = {
    async query(sql, params) {
      const key = String(params[0]);
      const row = rows.get(key);
      if (sql === SESSION_SQL.get) return { rows: row && !row.revoked ? [{ value: row.value }] : [] };
      if (sql === SESSION_SQL.set) {
        if (row) row.value = String(params[1]);
        else rows.set(key, { value: String(params[1]), revoked: false });
        return { rows: [] };
      }
      if (sql === SESSION_SQL.revoke) {
        log.push(`revoke ${key}`);
        if (row) row.revoked = true;
        return { rows: [] };
      }
      if (sql === SESSION_SQL.list) {
        return {
          rows: [...rows]
            .filter(([stored, entry]) => stored.startsWith(key) && !entry.revoked)
            .map(([stored, entry]) => ({ key: stored, value: entry.value })),
        };
      }
      if (sql === SESSION_SQL.sweep) return { rows: [] };
      throw new Error(`unexpected SQL: ${sql}`);
    },
  };
  return { rows, log, client };
}

function recordingClient(failure?: Error) {
  const queries: [string, unknown[]][] = [];
  const client: SqlClient = {
    async query(sql, params) {
      queries.push([sql, params]);
      if (failure) throw failure;
      return { rows: [] };
    },
  };
  return { queries, client };
}

test("a session's lifetime reaches the database as seconds, and every write sweeps what has expired", async () => {
  const { queries, client } = recordingClient();
  await new PgKeyValueAdapter(() => client).set("u1:s1", '{"ip":null}', 3600, SESSION_COLLECTION);
  assert.deepEqual(queries, [
    [SESSION_SQL.set, [`${SESSION_COLLECTION}:u1:s1`, '{"ip":null}', 3600]],
    [SESSION_SQL.sweep, []],
  ]);
  assert.match(SESSION_SQL.set, /now\(\) \+ make_interval\(secs => \$3\)/);
});

test("a failed write is logged and resolves; reads, revokes and listings fail loudly", async () => {
  const { client } = recordingClient(new Error("connection refused"));
  const lines: string[] = [];
  const store = new PgKeyValueAdapter(() => client, { error: (line: string) => void lines.push(line) });
  await store.set("u1:s1", "{}", 3600, SESSION_COLLECTION);
  assert.deepEqual(lines, ["Console sessions: could not store a session: connection refused"]);
  await assert.rejects(store.get("u1:s1", SESSION_COLLECTION), /connection refused/);
  await assert.rejects(store.delete("u1:s1", SESSION_COLLECTION), /connection refused/);
  await assert.rejects(store.listByPrefix("u1:", 500, SESSION_COLLECTION), /connection refused/);
});

test("a listing hands the plugin back its own keys, without the collection", async () => {
  const table = sessionTable();
  const store = new PgKeyValueAdapter(() => table.client);
  await store.set("u1:s1", "one", 60, SESSION_COLLECTION);
  await store.set("u1:s2", "two", 60, SESSION_COLLECTION);
  await store.set("u10:s3", "other", 60, SESSION_COLLECTION);
  assert.deepEqual([...table.rows.keys()], ["session:u1:s1", "session:u1:s2", "session:u10:s3"]);
  assert.deepEqual(await store.listByPrefix("u1:", 500, SESSION_COLLECTION), [{ "u1:s1": "one" }, { "u1:s2": "two" }]);
  assert.equal(await store.get("u1:s2", SESSION_COLLECTION), "two");
  assert.equal(await store.get("u1:s2"), null);
});

test("the client-address header comes from the environment, trimmed; blank means AdminForth's default", () => {
  assert.equal(clientIpHeaderOf({ ADMINFORTH_CLIENT_IP_HEADER: " X-Real-IP " }), "X-Real-IP");
  for (const blank of [undefined, "", "   "]) {
    assert.equal(clientIpHeaderOf({ ADMINFORTH_CLIENT_IP_HEADER: blank }), undefined, JSON.stringify(blank));
  }
});

test("sessions.manage is a high-risk door that no seeded role holds, only the wildcard", async () => {
  const { CONSOLE_CATALOG_INPUT } = await import("./index.js");
  assert.equal(SESSIONS_DOOR, "custom:sessions.manage");
  assert.equal(DOORS.find((door) => `custom:${door.door}` === SESSIONS_DOOR)?.risk, "high");
  for (const role of seedRoleGrants(CONSOLE_CATALOG_INPUT)) {
    assert.equal(can(new Set(role.permissions), SESSIONS_DOOR), false, role.name);
  }
  assert.equal(can(new Set([WILDCARD]), SESSIONS_DOOR), true);
});

interface Session {
  pk: string;
  username: string;
  role: string;
  sessionId: string;
  cookie: string;
}

type Handler = (input: unknown) => Promise<unknown>;

// The console as index.ts builds it, over a Map for Postgres and a list for the audit trail.
async function liveConsole(t: TestContext) {
  const { admin } = await import("./index.js");
  const table = sessionTable();
  const audits: Row[] = [];
  const state = { auditFails: false };
  const users = new Map<string, Row>();
  const grants: Record<string, string[]> = {
    operator: ["admin_users:show", "admin_users:list"],
    security_admin: [WILDCARD],
  };
  const resources: Record<string, unknown> = {
    admin_users: { dataConnector: { client: table.client } },
    admin_roles: {
      get: async (filters: { value?: unknown }[]) => {
        const name = String(filters[0]?.value);
        return Object.hasOwn(grants, name) ? { permissions: grants[name] } : null;
      },
    },
    audit_events: {
      create: async (row: Row) => {
        table.log.push(`audit ${String(row.action)}`);
        if (state.auditFails) return { ok: false, error: "audit trail unavailable" };
        audits.push(row);
        return { ok: true };
      },
    },
  };
  const { resource, getUserByPk } = admin;
  admin.resource = ((id: string) => resources[id]) as typeof admin.resource;
  admin.getUserByPk = (async (pk: string) => users.get(pk) ?? null) as typeof admin.getUserByPk;
  t.after(() => {
    admin.resource = resource;
    admin.getUserByPk = getUserByPk;
  });

  const plugin = admin.activatedPlugins.find((candidate) => candidate instanceof UserSessionsPlugin);
  assert.ok(plugin instanceof UserSessionsPlugin, "the console installs the user-sessions plugin");
  const endpoints = new Map<string, Handler>();
  plugin.setupEndpoints({
    endpoint: (options: { path: string; handler: Handler }) => void endpoints.set(options.path, options.handler),
  } as never);

  // AdminForth's own authorize step, in front of a handler that answers 200.
  const app = express();
  app.post("/admin/probe", admin.express.authorize((_req: unknown, res: express.Response) => res.json({ ok: true })));
  const server = app.listen(0);
  t.after(() => server.close());
  await once(server, "listening");
  const probe = `http://127.0.0.1:${(server.address() as AddressInfo).port}/admin/probe`;

  const session = (pk: string, role: string, sessionId = `${pk}-browser`): Session => {
    // Enrolled: twoFactor.ts refuses any session whose account has no second factor on record.
    users.set(pk, { id: pk, email: `${pk}@example.test`, role, twofa_secret: "ENROLLED" });
    return { pk, username: `${pk}@example.test`, role, sessionId, cookie: "" };
  };

  // AdminForth's sign-in: it sets the cookie, then runs every afterSessionCreated hook.
  const signIn = async (who: Session, headers: Record<string, string> = {}) => {
    await admin.auth.setAuthCookie({
      expireInDuration: "1h",
      response: { setHeader: (_name: string, value: string) => void (who.cookie = value.split(";")[0]) },
      username: who.username,
      pk: who.pk,
      sessionId: who.sessionId,
      extra: { headers } as never,
    });
  };

  const status = async (cookie: string) => (await fetch(probe, { method: "POST", headers: { cookie } })).status;

  // What the websocket holds: the verified token, with no adminUserAuthorize hook run.
  const socketUser = (who: Session) =>
    admin.auth.verify(who.cookie.slice(who.cookie.indexOf("=") + 1), "auth") as Promise<AdminUser>;

  const call = async (path: string, who: Session, body: Row) => {
    const [key, value] = who.cookie.split("=");
    const verdict = await admin.auth.authorizeByCookies({ cookies: [{ key, value }], response: {} as never, extra: {} as never });
    assert.equal(verdict.status, "ok", `${who.pk} is not signed in`);
    const adminUser = (verdict as { adminUser: unknown }).adminUser;
    const response = { status: 200, setStatus(code: number) { this.status = code; } };
    const output = await endpoints.get(path)!({ adminUser, body, response });
    return { status: response.status, output: output as Row };
  };

  return { admin, table, audits, state, endpoints, session, signIn, status, socketUser, call };
}

test("the console keeps sessions in Postgres, reads the client address from its header, and trusts no country header", async (t) => {
  const live = await liveConsole(t);
  const plugin = live.admin.activatedPlugins.find((candidate) => candidate instanceof UserSessionsPlugin) as UserSessionsPlugin;
  assert.ok(plugin.options.keyValueAdapter instanceof PgKeyValueAdapter);
  assert.equal(plugin.options.collection, SESSION_COLLECTION);
  assert.equal(plugin.options.countryHeader, "");
  assert.equal(live.admin.config.auth!.clientIpHeader, "X-Console-Client");

  const owner = live.session("u1", "operator");
  await live.signIn(owner, {
    "x-console-client": "1.1.1.1",
    "x-forwarded-for": "9.9.9.9",
    "cf-ipcountry": "NL",
    "user-agent": "console-test",
  });
  const stored = JSON.parse(live.table.rows.get(`${SESSION_COLLECTION}:u1:u1-browser`)!.value);
  assert.equal(stored.ip, "1.1.1.1");
  assert.equal(stored.country, null);
  assert.equal(stored.user_agent, "console-test");
});

test("a stored session answers 200; once revoked it answers 401 and its socket subscribes to nothing", async (t) => {
  const live = await liveConsole(t);
  const owner = live.session("u1", "operator");
  await live.signIn(owner);
  assert.equal(await live.status(owner.cookie), 200);
  const subscribe = live.admin.config.auth!.websocketTopicAuth!;
  assert.equal(await subscribe("/showPage/withdrawals/1", await live.socketUser(owner)), true);

  assert.deepEqual(await live.call("/plugin/user-sessions/revoke", owner, { sessionId: owner.sessionId }), {
    status: 200,
    output: { ok: true },
  });
  assert.equal(await live.status(owner.cookie), 401);
  assert.equal(await subscribe("/showPage/withdrawals/1", await live.socketUser(owner)), false);
});

test("a token whose session was never stored answers 401; one issued before the plugin carries no session id and passes", async (t) => {
  const live = await liveConsole(t);
  live.session("u1", "operator");
  const token = (payload: Row) => `adminforth_fiatless_jwt=${live.admin.auth.issueJWT(payload, "auth", 3600)}`;
  assert.equal(await live.status(token({ username: "u1@example.test", pk: "u1", sessionId: "never-stored" })), 401);
  assert.equal(await live.status(token({ username: "u1@example.test", pk: "u1" })), 200);
});

test("anyone may revoke their own session; another user's need custom:sessions.manage", async (t) => {
  const live = await liveConsole(t);
  const target = live.session("u1", "operator");
  const operator = live.session("u2", "operator");
  const admin = live.session("u3", "security_admin");
  for (const who of [target, operator, admin]) await live.signIn(who);

  const refused = { status: 403, output: { error: "Not allowed to manage sessions of this user" } };
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke", operator, { sessionId: target.sessionId, userPk: "u1" }), refused);
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", operator, { userPk: "u1" }), refused);
  assert.deepEqual(await live.call("/plugin/user-sessions/list", operator, { userPk: "u1" }), {
    status: 200,
    output: { allowed: false, sessions: [] },
  });
  assert.equal(await live.status(target.cookie), 200, "a refused revoke still ended the session");
  assert.deepEqual(live.table.log, [], "a refused revoke was recorded or reached the store");

  const listed = await live.call("/plugin/user-sessions/list", admin, { userPk: "u1" });
  assert.deepEqual((listed.output.sessions as Row[]).map((row) => row.sessionId), [target.sessionId]);
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: "u1" }), {
    status: 200,
    output: { ok: true, revoked: 1 },
  });
  assert.equal(await live.status(target.cookie), 401);

  assert.deepEqual(await live.call("/plugin/user-sessions/revoke", operator, { sessionId: operator.sessionId }), {
    status: 200,
    output: { ok: true },
  });
  assert.equal(await live.status(operator.cookie), 401);
  assert.equal(await live.status(admin.cookie), 200);
});

test("each revoke is audited before it runs, and refused when the audit row cannot be written", async (t) => {
  const live = await liveConsole(t);
  const target = live.session("u1", "operator");
  const admin = live.session("u3", "security_admin");
  for (const who of [target, admin]) await live.signIn(who);

  live.state.auditFails = true;
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: "u1" }), {
    status: 503,
    output: { error: "Could not record console audit evidence: audit trail unavailable" },
  });
  assert.equal((await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: "u1" })).status, 503);
  assert.deepEqual(live.table.log, [
    "audit admin_console.admin_users.revoke_session",
    "audit admin_console.admin_users.revoke_other_sessions",
  ]);
  assert.equal(await live.status(target.cookie), 200);

  live.state.auditFails = false;
  live.table.log.length = 0;
  await live.call("/plugin/user-sessions/list", admin, { userPk: "u1" });
  assert.deepEqual(live.table.log, [], "a listing is not audited");
  await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: "u1" });
  await live.call("/plugin/user-sessions/revoke-others", admin, {});
  assert.deepEqual(live.table.log, [
    "audit admin_console.admin_users.revoke_session",
    `revoke ${SESSION_COLLECTION}:u1:u1-browser`,
    "audit admin_console.admin_users.revoke_other_sessions",
  ]);
  assert.deepEqual(
    live.audits.map((row) => [row.action, row.actor_id, row.target_type, row.target_id, row.metadata]),
    [
      ["admin_console.admin_users.revoke_session", "u3@example.test", "admin_user", "u1", { session_id: "u1-browser", actor_role: "security_admin" }],
      ["admin_console.admin_users.revoke_other_sessions", "u3@example.test", "admin_user", "u3", { actor_role: "security_admin" }],
    ],
  );
});

test("the plugin serves exactly its list and two revokes", async (t) => {
  const live = await liveConsole(t);
  assert.deepEqual([...live.endpoints.keys()].sort(), [
    "/plugin/user-sessions/list",
    "/plugin/user-sessions/revoke",
    "/plugin/user-sessions/revoke-others",
  ]);
});
