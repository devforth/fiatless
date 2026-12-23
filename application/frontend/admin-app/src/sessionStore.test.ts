import test, { type TestContext } from "node:test";
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import type { AddressInfo } from "node:net";
import express from "express";
import type { AdminUser } from "adminforth";
import UserSessionsPlugin from "@adminforth/user-sessions";

import {
  PgKeyValueAdapter,
  SESSION_COLLECTION,
  SESSION_HOURS,
  SESSION_SQL,
  SESSIONS_DOOR,
  clientIpHeaderOf,
  revokeSessionsOf,
  type SqlClient,
} from "./sessionStore.js";
import { DOORS, WILDCARD, can } from "./permissions.js";
import { seedRoleGrants } from "./seedRoles.js";
import { auditSources, trustedProxiesOf } from "./consoleAudit.js";

// AdminForth reads it once, when index.js builds the console; nothing imports index.js before this line runs.
process.env.ADMINFORTH_CLIENT_IP_HEADER = " X-Console-Client ";
process.env.ADMINFORTH_SECRET = "sessions-test-secret";

type Row = Record<string, unknown>;

// Postgres's uuid input: any case, braces, a hyphen after any group of four digits; anything else is 22P02.
function pgUuid(text: unknown): string {
  const match = /^(\{?)((?:[0-9a-f]{4}-?){7}[0-9a-f]{4})(\}?)$/i.exec(String(text));
  if (!match || match[1].length !== match[3].length) {
    throw Object.assign(new Error(`invalid input syntax for type uuid: "${String(text)}"`), { code: "22P02" });
  }
  const hex = match[2].replaceAll("-", "").toLowerCase();
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join("-");
}

// Spellings of one uuid that Postgres reads as the same value.
const SPELLINGS: ((id: string) => string)[] = [
  (id) => id.toUpperCase(),
  (id) => `{${id}}`,
  (id) => id.replaceAll("-", ""),
  (id) => `{${id.replaceAll("-", "").toUpperCase()}}`,
  (id) => id.replaceAll("-", "").match(/.{4}/g)!.join("-"),
];

// SESSION_SQL on a Map; the Go suite runs the same statements against Postgres.
function sessionTable() {
  const rows = new Map<string, { value: string; revoked: boolean }>();
  const log: string[] = [];
  // connectionsFail: the next deletes of AI client connections throw.
  const state = { connectionsFail: false };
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
      if (sql === SESSION_SQL.revokeConnections) {
        log.push(`connections ${key}`);
        if (state.connectionsFail) throw new Error("connection to the database lost");
        return { rows: [] };
      }
      throw new Error(`unexpected SQL: ${sql}`);
    },
  };
  return { rows, log, client, state };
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

test("no session outlives the console's bound: a day-long sign-in is stored for twelve hours", async () => {
  const { queries, client } = recordingClient();
  const store = new PgKeyValueAdapter(() => client);
  // AdminForth signs an unticked "remember me" in for a day; the bound is the ticked one.
  for (const [asked, stored] of [
    [86_400, SESSION_HOURS * 3600],
    [SESSION_HOURS * 3600 + 1, SESSION_HOURS * 3600],
    [600, 600],
    [undefined, null],
  ] as const) {
    queries.length = 0;
    await store.set("u1:s1", "{}", asked, SESSION_COLLECTION);
    assert.deepEqual(queries[0], [SESSION_SQL.set, [`${SESSION_COLLECTION}:u1:s1`, "{}", stored]], String(asked));
  }
  assert.equal(SESSION_HOURS, 12);
  const { admin } = await import("./index.js");
  assert.equal(admin.config.auth?.rememberMeDuration, "12h");
  // A touch re-sends the token's remaining life; Postgres keeps the earlier expiry (checked there by the Go suite).
  assert.match(SESSION_SQL.set, /expires_at = LEAST\(admin_console_sessions\.expires_at, EXCLUDED\.expires_at\)/);
});

test("revoking an account's sessions keeps only the one named, and none by default", async () => {
  const { queries, client } = recordingClient();
  await revokeSessionsOf(client, "u1");
  await revokeSessionsOf(client, "u1", "s9");
  assert.deepEqual(queries, [
    [SESSION_SQL.revokeAll, [`${SESSION_COLLECTION}:u1:`, ""]],
    [SESSION_SQL.revokeConnections, ["u1"]],
    [SESSION_SQL.revokeAll, [`${SESSION_COLLECTION}:u1:`, `${SESSION_COLLECTION}:u1:s9`]],
    [SESSION_SQL.revokeConnections, ["u1"]],
  ]);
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
  // accountError: what the connector throws on the next account reads.
  const state: { auditFails: boolean; accountError?: Error } = { auditFails: false };
  const accountReads: unknown[] = [];
  const users = new Map<string, Row>();
  const grants: Record<string, string[]> = {
    operator: ["admin_users:show", "admin_users:list"],
    security_admin: [WILDCARD],
    helpdesk: [SESSIONS_DOOR],
  };
  const resources: Record<string, unknown> = {
    admin_users: {
      dataConnector: { client: table.client },
      // id is a uuid column: compared by value, and text that is no uuid is refused.
      get: async (filters: { field?: unknown; operator?: unknown; value?: unknown }[]) => {
        assert.deepEqual([filters.length, filters[0]?.field, filters[0]?.operator], [1, "id", "eq"]);
        accountReads.push(filters[0].value);
        if (state.accountError) throw state.accountError;
        return users.get(pgUuid(filters[0].value)) ?? null;
      },
    },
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
  app.post(
    "/admin/probe",
    admin.express.authorize((_req: unknown, res: express.Response) => res.json({ ok: true })),
  );
  const server = app.listen(0);
  t.after(() => server.close());
  await once(server, "listening");
  const probe = `http://127.0.0.1:${(server.address() as AddressInfo).port}/admin/probe`;

  // An account as Postgres returns it: a lower-case uuid id.
  const session = (role: string, sessionId = randomUUID()): Session => {
    const pk = randomUUID();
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
    const verdict = await admin.auth.authorizeByCookies({
      cookies: [{ key, value }],
      response: {} as never,
      extra: {} as never,
    });
    assert.equal(verdict.status, "ok", `${who.pk} is not signed in`);
    const adminUser = (verdict as { adminUser: unknown }).adminUser;
    const response = {
      status: 200,
      setStatus(code: number) {
        this.status = code;
      },
    };
    const output = await endpoints.get(path)!({ adminUser, body, response });
    return { status: response.status, output: output as Row };
  };

  return { admin, table, audits, state, accountReads, endpoints, session, signIn, status, socketUser, call };
}

test("the console keeps sessions in Postgres, reads the client address from its header, and trusts no country header", async (t) => {
  const live = await liveConsole(t);
  const plugin = live.admin.activatedPlugins.find(
    (candidate) => candidate instanceof UserSessionsPlugin,
  ) as UserSessionsPlugin;
  assert.ok(plugin.options.keyValueAdapter instanceof PgKeyValueAdapter);
  assert.equal(plugin.options.collection, SESSION_COLLECTION);
  assert.equal(plugin.options.countryHeader, "");
  assert.equal(live.admin.config.auth!.clientIpHeader, "X-Console-Client");

  const headers = {
    "x-console-client": "1.1.1.1",
    "x-forwarded-for": "9.9.9.9",
    "cf-ipcountry": "NL",
    "user-agent": "console-test",
  };
  // Through auditSources, as index.ts mounts it: from loopback, a trusted proxy by default.
  const from = (peer: string, who: Session) =>
    new Promise<void>((resolve, reject) =>
      auditSources("X-Console-Client", trustedProxiesOf({}))(
        { headers, socket: { remoteAddress: peer } } as never,
        { setHeader() {} } as never,
        () => void live.signIn(who, headers).then(resolve, reject),
      ),
    );
  const owner = live.session("operator");
  await from("127.0.0.1", owner);
  const stored = JSON.parse(live.table.rows.get(`${SESSION_COLLECTION}:${owner.pk}:${owner.sessionId}`)!.value);
  assert.equal(stored.ip, "1.1.1.1");
  assert.equal(stored.country, null);
  assert.equal(stored.user_agent, "console-test");
  // From any other peer the headers are its own claim, and no address it names is kept.
  const other = live.session("operator");
  await from("198.51.100.7", other);
  const claimed = JSON.parse(live.table.rows.get(`${SESSION_COLLECTION}:${other.pk}:${other.sessionId}`)!.value);
  assert.ok(!["1.1.1.1", "9.9.9.9"].includes(claimed.ip), claimed.ip);
});

test("a stored session answers 200; once revoked it answers 401 and its socket subscribes to nothing", async (t) => {
  const live = await liveConsole(t);
  const owner = live.session("operator");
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

test("a sign-in's row names the account's role; an account read that fails leaves out the role, never the sign-in", async (t) => {
  const live = await liveConsole(t);
  const owner = live.session("operator");
  await live.signIn(owner);
  const logged = t.mock.method(console, "error", () => {});
  live.state.accountError = new Error("connection reset");
  const other = live.session("security_admin");
  await live.signIn(other);
  delete live.state.accountError;
  assert.equal(await live.status(other.cookie), 200);
  assert.deepEqual(
    live.audits
      .filter((row) => row.action === "admin_console.admin_users.sign_in")
      .map((row) => [row.target_id, (row.metadata as Row).actor_role]),
    [
      [owner.pk, "operator"],
      [other.pk, null],
    ],
  );
  assert.ok(
    logged.mock.calls.some((call) => String(call.arguments[0]).startsWith(`the role of ${other.pk} was not read`)),
  );
});

test("a token whose session was never stored answers 401, and so does one with no session id", async (t) => {
  const live = await liveConsole(t);
  const owner = live.session("operator");
  const token = (payload: Row) => `adminforth_fiatless_jwt=${live.admin.auth.issueJWT(payload, "auth", 3600)}`;
  assert.equal(await live.status(token({ username: owner.username, pk: owner.pk, sessionId: "never-stored" })), 401);
  // From before the sessions plugin, or minted with the secret: no session to revoke, so no way in.
  for (const sessionId of [undefined, null, ""]) {
    assert.equal(
      await live.status(token({ username: owner.username, pk: owner.pk, sessionId })),
      401,
      JSON.stringify(sessionId),
    );
  }
  const socket = await live.admin.auth.verify(token({ username: owner.username, pk: owner.pk }).split("=")[1], "auth");
  assert.equal(await live.admin.config.auth!.websocketTopicAuth!("/showPage/withdrawals/1", socket as never), false);
  // The same account with a stored session is let in: the refusals above are the missing session id.
  await live.signIn(owner);
  assert.equal(await live.status(owner.cookie), 200);
});

test("anyone may revoke their own session; another user's need custom:sessions.manage", async (t) => {
  const live = await liveConsole(t);
  const target = live.session("operator");
  const operator = live.session("operator");
  const admin = live.session("security_admin");
  for (const who of [target, operator, admin]) await live.signIn(who);
  // Each sign-in writes its own row (loginLimit.ts): only the door's count here.
  live.table.log.length = 0;

  const refused = { status: 403, output: { error: "Not allowed to manage sessions of this user" } };
  for (const userPk of [target.pk, ...SPELLINGS.map((spell) => spell(target.pk))]) {
    assert.deepEqual(
      await live.call("/plugin/user-sessions/revoke", operator, { sessionId: target.sessionId, userPk }),
      refused,
    );
    assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", operator, { userPk }), refused);
    assert.deepEqual(await live.call("/plugin/user-sessions/list", operator, { userPk }), {
      status: 200,
      output: { allowed: false, sessions: [] },
    });
  }
  assert.equal(await live.status(target.cookie), 200, "a refused revoke still ended the session");
  assert.deepEqual(live.table.log, [], "a refused revoke was recorded or reached the store");

  const listed = await live.call("/plugin/user-sessions/list", admin, { userPk: target.pk });
  assert.deepEqual(
    (listed.output.sessions as Row[]).map((row) => row.sessionId),
    [target.sessionId],
  );
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk }), {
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

test("a session id that is no uuid is refused before the audit row, which would keep it whatever its length", async (t) => {
  const live = await liveConsole(t);
  const observer = live.session("operator");
  await live.signIn(observer);
  live.table.log.length = 0;
  for (const sessionId of [
    "a".repeat(90_000),
    "x\u0000",
    "\ud800",
    `${observer.sessionId} `,
    `{${observer.sessionId}}`,
  ]) {
    assert.deepEqual(await live.call("/plugin/user-sessions/revoke", observer, { sessionId }), {
      status: 400,
      output: { error: "Not a session id." },
    });
  }
  assert.deepEqual(live.table.log, [], "a refused id was recorded or reached the store");
  assert.equal(await live.status(observer.cookie), 200);
});

test("the sessions door refuses an account that outranks its holder, unlisted and signed in; a peer it opens", async (t) => {
  const live = await liveConsole(t);
  const helpdesk = live.session("helpdesk");
  const owner = live.session("security_admin");
  const operator = live.session("operator");
  const peer = live.session("helpdesk");
  for (const who of [helpdesk, owner, operator, peer]) await live.signIn(who);
  live.table.log.length = 0;
  live.audits.length = 0;

  for (const [target, beyond] of [
    [owner, "\\*"],
    [operator, "admin_users:list, admin_users:show"],
  ] as const) {
    assert.deepEqual(await live.call("/plugin/user-sessions/list", helpdesk, { userPk: target.pk }), {
      status: 200,
      output: { allowed: false, sessions: [] },
    });
    for (const [path, body] of [
      ["/plugin/user-sessions/revoke", { sessionId: target.sessionId, userPk: target.pk }],
      ["/plugin/user-sessions/revoke-others", { userPk: target.pk }],
    ] as const) {
      const refused = await live.call(path, helpdesk, body);
      assert.equal(refused.status, 403, `${path} ${target.role}`);
      assert.match(
        String(refused.output.error),
        new RegExp(`^Managing this account's sessions needs permissions your own role does not hold: ${beyond}\\.$`),
      );
    }
    assert.equal(await live.status(target.cookie), 200, `${target.role} was signed out by a lower role`);
  }
  assert.deepEqual(live.table.log, [], "a refused call was audited or reached the store");

  // A peer is not outranked: listed, signed out and audited.
  const listed = await live.call("/plugin/user-sessions/list", helpdesk, { userPk: peer.pk });
  assert.deepEqual(
    (listed.output.sessions as Row[]).map((row) => row.sessionId),
    [peer.sessionId],
  );
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", helpdesk, { userPk: peer.pk }), {
    status: 200,
    output: { ok: true, revoked: 1 },
  });
  assert.equal(await live.status(peer.cookie), 401);
  assert.deepEqual(
    live.audits.map((row) => [row.action, row.target_id]),
    [["admin_console.admin_users.revoke_other_sessions", peer.pk]],
  );
});

test("each revoke is audited before it runs, and refused when the audit row cannot be written", async (t) => {
  const live = await liveConsole(t);
  const target = live.session("operator");
  const admin = live.session("security_admin");
  for (const who of [target, admin]) await live.signIn(who);
  // Each sign-in writes its own row (loginLimit.ts): only the door's count here.
  live.table.log.length = 0;
  live.audits.length = 0;

  live.state.auditFails = true;
  assert.deepEqual(
    await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: target.pk }),
    {
      status: 503,
      output: { error: "This change could not be recorded, so it was not made. Try again." },
    },
  );
  assert.equal((await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk })).status, 503);
  assert.deepEqual(live.table.log, [
    "audit admin_console.admin_users.revoke_session",
    "audit admin_console.admin_users.revoke_other_sessions",
  ]);
  assert.equal(await live.status(target.cookie), 200);

  live.state.auditFails = false;
  live.table.log.length = 0;
  await live.call("/plugin/user-sessions/list", admin, { userPk: target.pk });
  assert.deepEqual(live.table.log, [], "a listing is not audited");
  await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: target.pk });
  await live.call("/plugin/user-sessions/revoke-others", admin, {});
  assert.deepEqual(live.table.log, [
    "audit admin_console.admin_users.revoke_session",
    `revoke ${SESSION_COLLECTION}:${target.pk}:${target.sessionId}`,
    "audit admin_console.admin_users.revoke_other_sessions",
    `connections ${admin.pk}`,
  ]);
  assert.deepEqual(
    live.audits.map((row) => [row.action, row.actor_id, row.target_type, row.target_id, row.metadata]),
    [
      [
        "admin_console.admin_users.revoke_session",
        admin.username,
        "admin_user",
        target.pk,
        { session_id: target.sessionId, actor_role: "security_admin", actor_account_id: admin.pk },
      ],
      [
        "admin_console.admin_users.revoke_other_sessions",
        admin.username,
        "admin_user",
        admin.pk,
        { actor_role: "security_admin", actor_account_id: admin.pk },
      ],
    ],
  );
});

test("ending all of an account's sessions ends its AI clients' connections; one session, a refusal or a failed end does not", async (t) => {
  const live = await liveConsole(t);
  const target = live.session("operator");
  const admin = live.session("security_admin");
  const operator = live.session("operator");
  for (const who of [target, admin, operator]) await live.signIn(who);
  const ends = () => live.table.log.filter((line) => line.startsWith("connections "));

  await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: target.pk });
  await live.call("/plugin/user-sessions/revoke-others", operator, { userPk: admin.pk });
  assert.deepEqual(ends(), [], "one revoked session, or a refused end, ended the connections");

  target.sessionId = randomUUID();
  await live.signIn(target);
  assert.equal(await live.status(target.cookie), 200);
  live.table.state.connectionsFail = true;
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk.toUpperCase() }), {
    status: 503,
    output: { error: "The sessions were ended, but not the account's AI client connections. Try again." },
  });
  assert.equal(await live.status(target.cookie), 401, "the sessions were not ended before the connections");
  live.table.state.connectionsFail = false;
  // The retry ends no session, and the connections of the account as stored.
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk }), {
    status: 200,
    output: { ok: true, revoked: 0 },
  });
  assert.deepEqual(ends(), [`connections ${target.pk}`, `connections ${target.pk}`]);
});

test("any spelling of an account's id reaches its sessions: listed, revoked one by one or all, and audited under the stored id", async (t) => {
  const live = await liveConsole(t);
  const admin = live.session("security_admin");
  await live.signIn(admin);
  const audited = () => live.audits.map((row) => [row.action, row.target_id]);

  for (const spell of SPELLINGS) {
    for (const door of ["list", "revoke", "revoke-others"]) {
      const target = live.session("operator");
      await live.signIn(target);
      const userPk = spell(target.pk);
      const what = `${door} ${userPk}`;
      assert.equal(await live.status(target.cookie), 200, what);
      live.audits.length = 0;

      if (door === "list") {
        const listed = await live.call("/plugin/user-sessions/list", admin, { userPk });
        assert.deepEqual(
          (listed.output.sessions as Row[]).map((row) => row.sessionId),
          [target.sessionId],
          what,
        );
        continue;
      }
      const reply =
        door === "revoke"
          ? await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk })
          : await live.call("/plugin/user-sessions/revoke-others", admin, { userPk });
      assert.deepEqual(
        reply,
        { status: 200, output: door === "revoke" ? { ok: true } : { ok: true, revoked: 1 } },
        what,
      );
      assert.equal(await live.status(target.cookie), 401, `${what}: the session is still open`);
      assert.deepEqual(
        audited(),
        [[`admin_console.admin_users.${door === "revoke" ? "revoke_session" : "revoke_other_sessions"}`, target.pk]],
        what,
      );
    }
  }
  assert.equal(await live.status(admin.cookie), 200, "revoking another account ended the caller's session");
});

test("an id that names no account is refused before any row or revoke, a malformed one included", async (t) => {
  const live = await liveConsole(t);
  const admin = live.session("security_admin");
  const bystander = live.session("operator");
  for (const who of [admin, bystander]) await live.signIn(who);
  live.table.log.length = 0;

  for (const userPk of [
    randomUUID(),
    randomUUID().toUpperCase(),
    "not-a-uuid",
    `{${bystander.pk}`,
    `${bystander.pk}-`,
    "",
  ]) {
    const refused = { status: 404, output: { error: "No such account." } };
    assert.deepEqual(await live.call("/plugin/user-sessions/list", admin, { userPk }), refused, userPk);
    assert.deepEqual(
      await live.call("/plugin/user-sessions/revoke", admin, { sessionId: bystander.sessionId, userPk }),
      refused,
      userPk,
    );
    assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk }), refused, userPk);
  }
  assert.deepEqual(live.table.log, [], "a refused call was audited or reached the store");
  assert.equal(await live.status(bystander.cookie), 200);
});

// The grant comes first: answering 404 to one id and 403 to another would tell who has an account.
test("without the grant, any id is refused before an account is read, unknown and malformed ones included", async (t) => {
  const live = await liveConsole(t);
  const operator = live.session("operator");
  const bystander = live.session("operator");
  for (const who of [operator, bystander]) await live.signIn(who);
  live.table.log.length = 0;
  // Each sign-in's own row reads its account's role.
  live.accountReads.length = 0;

  const refused = { status: 403, output: { error: "Not allowed to manage sessions of this user" } };
  for (const userPk of [
    randomUUID(),
    randomUUID().toUpperCase(),
    "not-a-uuid",
    `{${bystander.pk}`,
    `${bystander.pk}-`,
    "",
    bystander.pk,
  ]) {
    assert.deepEqual(
      await live.call("/plugin/user-sessions/list", operator, { userPk }),
      { status: 200, output: { allowed: false, sessions: [] } },
      userPk,
    );
    assert.deepEqual(
      await live.call("/plugin/user-sessions/revoke", operator, { sessionId: bystander.sessionId, userPk }),
      refused,
      userPk,
    );
    assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", operator, { userPk }), refused, userPk);
  }
  assert.deepEqual(live.accountReads, [], "an account was read for a caller without the grant");
  assert.deepEqual(live.table.log, [], "a refused call was audited or reached the store");
  assert.equal(await live.status(bystander.cookie), 200);
});

test("an account read that fails for any reason but a malformed id answers 503, audits nothing and revokes nothing", async (t) => {
  const live = await liveConsole(t);
  const admin = live.session("security_admin");
  const target = live.session("operator");
  for (const who of [admin, target]) await live.signIn(who);
  live.table.log.length = 0;

  const unavailable = { status: 503, output: { error: "The account could not be read." } };
  const errors: string[] = [];
  const logged = console.error;
  console.error = (line: unknown) => void errors.push(String(line));
  t.after(() => {
    console.error = logged;
  });
  for (const code of ["08006", "57P01", "42501", undefined]) {
    live.state.accountError = Object.assign(new Error(`connector failed with ${code}`), { code });
    assert.deepEqual(
      await live.call("/plugin/user-sessions/list", admin, { userPk: target.pk }),
      unavailable,
      String(code),
    );
    assert.deepEqual(
      await live.call("/plugin/user-sessions/revoke", admin, { sessionId: target.sessionId, userPk: target.pk }),
      unavailable,
      String(code),
    );
    assert.deepEqual(
      await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk }),
      unavailable,
      String(code),
    );
  }
  console.error = logged;
  assert.deepEqual(live.table.log, [], "a failed read was audited or reached the store");
  assert.equal(await live.status(target.cookie), 200);
  // The cause stays in the log; the caller gets a state.
  assert.equal(errors.filter((line) => /connector failed with/.test(line)).length, 12, errors.join("\n"));

  // Only a malformed id is "no such account".
  live.state.accountError = Object.assign(new Error("invalid input syntax for type uuid"), { code: "22P02" });
  assert.deepEqual(await live.call("/plugin/user-sessions/revoke-others", admin, { userPk: target.pk }), {
    status: 404,
    output: { error: "No such account." },
  });
});

test("the plugin serves exactly its list and two revokes", async (t) => {
  const live = await liveConsole(t);
  assert.deepEqual([...live.endpoints.keys()].sort(), [
    "/plugin/user-sessions/list",
    "/plugin/user-sessions/revoke",
    "/plugin/user-sessions/revoke-others",
  ]);
});
