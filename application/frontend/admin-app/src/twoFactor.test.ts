import assert from "node:assert/strict";
import { createHmac, randomBytes, randomUUID } from "node:crypto";
import { once } from "node:events";
import type { Server } from "node:http";
import type { AddressInfo } from "node:net";
import test, { after } from "node:test";
import express from "express";
import AdminForth, { AdminForthBaseConnector, AdminForthDataTypes, runWithRequestContext } from "adminforth";
import type { AdminForthResource, AdminForthResourceColumn, IAdminForthAndOrFilter, IAdminForthSort } from "adminforth";
import { bootstrapAdminUser } from "./bootstrapAdmin.js";
import {
  DOORS,
  READ_BOUNDS,
  SERVER_ONLY_FIELDS,
  WILDCARD,
  catalogInputFromConfig,
  catalogKeys,
  doorKey,
} from "./permissions.js";
import { seedRoleGrants } from "./seedRoles.js";
import {
  CODE_LIMIT_ACTOR,
  CONFIRM_LOGIN_PATH,
  ENROL_SQL,
  FACTOR_ON_RECORD,
  REPLAYED_CODE,
  SIGN_IN_AGAIN,
  SIGN_IN_PATHS,
  SPEND_STEP_SQL,
  STEP_UP_CODE_PATH,
  STEP_UP_DIALOG_PATHS,
  STEP_UP_GRACE_SECONDS,
  STEP_UP_WRITE_PATHS,
  TWO_FACTOR_RESET,
  TWO_FACTOR_SECRET,
  WRONG_CODE,
  totpCode,
  twoFactorOptions,
} from "./twoFactor.js";
import { SESSION_COLLECTION, SESSION_SQL } from "./sessionStore.js";
import {
  FIRST_PASSWORD_COOKIE,
  FIRST_PASSWORD_EXPIRED,
  FIRST_PASSWORD_EXPIRES,
  FIRST_PASSWORD_PATH,
  FIRST_PASSWORD_SQL,
  PASSWORD_CHANGE_REQUIRED,
  PASSWORD_MIN_LENGTH,
  PASSWORD_PATTERN,
  SAME_PASSWORD,
  SET_PASSWORD_PAGE,
  SIGN_IN_ENDED,
  firstPasswordExpired,
} from "./firstPassword.js";
import { DEVICE_COOKIE, DEVICE_FOR, LOGIN_LIMIT_ACTOR } from "./loginLimit.js";
import { CONSENT_PATH, stepUpRefusal } from "./stepUp.js";
import { STEP_UP_PROMPT } from "../custom/shared/stepUp.js";
import { auditSource, auditSources, trustedProxiesOf } from "./consoleAudit.js";
import { initLiveUpdates } from "./api/live.js";
import { TOPIC_DEBOUNCE_MS } from "../custom/shared/liveTopics.js";

// Tokens are signed and checked inside this process only.
process.env.ADMINFORTH_SECRET = randomBytes(32).toString("hex");

type Row = Record<string, unknown>;
const tables = new Map<string, Row[]>();
const writes: string[] = [];
const refusingWrites = new Set<string>();

const rowsOf = (table: string): Row[] => {
  if (!tables.has(table)) tables.set(table, []);
  return tables.get(table)!;
};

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

// admin_users.id is a uuid column: Postgres compares it by value, whatever the spelling.
const byValue = (table: string, field: unknown, value: unknown) =>
  table === "admin_users" && field === "id" && value !== null && value !== undefined ? pgUuid(value) : value;

function matches(row: Row, filter: unknown, table: string): boolean {
  if (!filter) return true;
  if (Array.isArray(filter)) return filter.every((node) => matches(row, node, table));
  const node = filter as { operator?: string; field?: string; value?: unknown; subFilters?: unknown[] };
  if (node.subFilters) {
    return node.operator === "or"
      ? node.subFilters.some((sub) => matches(row, sub, table))
      : node.subFilters.every((sub) => matches(row, sub, table));
  }
  const text = (value: unknown) => (value === null || value === undefined ? "" : String(value));
  const actual = text(row[node.field ?? ""]);
  switch (node.operator) {
    case "eq":
      return actual === text(byValue(table, node.field, node.value));
    case "ne":
      return actual !== text(node.value);
    case "in":
      return (node.value as unknown[]).map(text).includes(actual);
    case "like":
    case "ilike": {
      const pattern = text(node.value)
        .replace(/[.*+?^${}()|[\]\\]/g, "\\$&")
        .replace(/%/g, ".*")
        .replace(/_/g, ".");
      return new RegExp(`^${pattern}$`, node.operator === "ilike" ? "i" : "").test(actual);
    }
    default:
      throw new Error(`the memory connector does not model ${node.operator}`);
  }
}

// user-sessions stores sign-ins through the connector's pool (sessionStore.ts): SESSION_SQL over a Map.
const sessions = new Map<string, string>();
const refusingSql = new Set<string>();
const sessionClient = {
  async query(sql: string, params: unknown[]) {
    if (refusingSql.has(sql)) throw new Error("the session table refused the statement");
    const key = String(params[0]);
    if (sql === SESSION_SQL.get) return { rows: sessions.has(key) ? [{ value: sessions.get(key) }] : [] };
    if (sql === SESSION_SQL.revokeAll) {
      writes.push(`revoke sessions ${key}`);
      for (const stored of [...sessions.keys()])
        if (stored.startsWith(key) && stored !== params[1]) sessions.delete(stored);
      return { rows: [] };
    }
    // The account's AI client connections go with its sessions (no connection is stored here).
    if (sql === SESSION_SQL.revokeConnections) return { rows: [] };
    // Twofa's replay guard runs its UPDATE through the same pool.
    if (sql === SPEND_STEP_SQL) {
      const account = rowsOf("admin_users").find((candidate) => candidate.id === key);
      const last = account?.twofa_last_step as number | null | undefined;
      if (!account || (last != null && last >= Number(params[1]))) return { rows: [] };
      account.twofa_last_step = Number(params[1]);
      return { rows: [{ id: key }] };
    }
    // ENROL_SQL's predicates as written; a Go test runs the statement itself as the console role.
    if (sql === ENROL_SQL) {
      const [, secret, step, hash, auditId] = params;
      const account = rowsOf("admin_users").find((candidate) => candidate.id === key);
      const last = account?.twofa_last_step as number | null | undefined;
      if (
        !account ||
        account[TWO_FACTOR_SECRET] != null ||
        account.password_hash !== hash ||
        (last != null && last >= Number(step))
      )
        return { rows: [] };
      Object.assign(account, { [TWO_FACTOR_SECRET]: secret, twofa_last_step: Number(step) });
      writes.push(`enrol admin_users ${key}`);
      rowsOf("audit_events").push({
        id: auditId,
        actor_type: "admin_user",
        actor_id: account.email,
        action: "admin_console.admin_users.twofa_enrolled",
        target_type: "admin_user",
        target_id: String(account.id),
        metadata: { actor_role: account.role, actor_account_id: String(account.id) },
      });
      return { rows: [{ target_id: String(account.id) }] };
    }
    // FIRST_PASSWORD_SQL's predicates as written; a Go test runs the statement itself as the console role.
    if (sql === FIRST_PASSWORD_SQL) {
      const [, hash, before, auditId, requestId] = params;
      const account = rowsOf("admin_users").find((candidate) => candidate.id === key);
      if (
        !account ||
        account[PASSWORD_CHANGE_REQUIRED] !== true ||
        account.password_hash !== before ||
        firstPasswordExpired(account)
      )
        return { rows: [] };
      Object.assign(account, {
        password_hash: hash,
        [PASSWORD_CHANGE_REQUIRED]: false,
        [FIRST_PASSWORD_EXPIRES]: null,
      });
      writes.push(`first password admin_users ${key}`);
      rowsOf("audit_events").push({
        id: auditId,
        actor_type: "admin_user",
        actor_id: account.email,
        action: "admin_console.admin_users.first_password_set",
        target_type: "admin_user",
        target_id: String(account.id),
        metadata: { actor_role: account.role, actor_account_id: String(account.id) },
        request_id: requestId,
      });
      return { rows: [{ target_id: String(account.id) }] };
    }
    if (sql === SESSION_SQL.set) sessions.set(key, String(params[1]));
    else if (sql === SESSION_SQL.revoke) sessions.delete(key);
    else if (sql !== SESSION_SQL.sweep) throw new Error(`unexpected SQL: ${sql}`);
    return { rows: [] };
  },
};

// Just enough of a database for AdminForth's own endpoints, hooks and the plugin to run unmodified.
class MemoryConnector extends AdminForthBaseConnector {
  async setupClient(): Promise<void> {
    this.client = sessionClient;
  }

  async discoverFields(resource: AdminForthResource) {
    const fields: Record<string, AdminForthResourceColumn> = {};
    for (const column of resource.columns) {
      if (column.virtual) continue;
      fields[column.name] = {
        name: column.name,
        type: column.type ?? AdminForthDataTypes.STRING,
        primaryKey: Boolean(column.primaryKey),
      } as AdminForthResourceColumn;
    }
    return fields;
  }

  getFieldValue(_field: AdminForthResourceColumn, value: unknown) {
    return value;
  }

  setFieldValue(_field: AdminForthResourceColumn, value: unknown) {
    return value;
  }

  async getDataWithOriginalTypes({
    resource,
    limit,
    offset,
    sort,
    filters,
  }: {
    resource: AdminForthResource;
    limit: number;
    offset: number;
    sort: IAdminForthSort[];
    filters: IAdminForthAndOrFilter;
  }) {
    // As PostgreSQL refuses a NUL in text.
    if (JSON.stringify(filters).includes("\\u0000")) throw new Error('invalid byte sequence for encoding "UTF8": 0x00');
    const found = rowsOf(resource.table).filter((row) => matches(row, filters, resource.table));
    for (const { field, direction } of [...(sort ?? [])].reverse()) {
      found.sort(
        (a, b) => String(a[field] ?? "").localeCompare(String(b[field] ?? "")) * (direction === "desc" ? -1 : 1),
      );
    }
    const start = offset ?? 0;
    return found.slice(start, limit ? start + limit : undefined).map((row) => ({ ...row }));
  }

  async getCount({ resource, filters }: { resource: AdminForthResource; filters: IAdminForthAndOrFilter }) {
    return rowsOf(resource.table).filter((row) => matches(row, filters, resource.table)).length;
  }

  async getAggregateWithOriginalTypes({
    resource,
    filters,
  }: {
    resource: AdminForthResource;
    filters: IAdminForthAndOrFilter;
  }) {
    return [{ count: rowsOf(resource.table).filter((row) => matches(row, filters, resource.table)).length }];
  }

  async createRecordOriginalValues({ resource, record }: { resource: AdminForthResource; record: Row }) {
    if (refusingWrites.has(resource.table)) throw new Error(`${resource.table} refused the write`);
    writes.push(`create ${resource.table}`);
    rowsOf(resource.table).push({ ...record });
    return record[this.getPrimaryKey(resource)] as string;
  }

  async updateRecordOriginalValues({
    resource,
    recordId,
    newValues,
  }: {
    resource: AdminForthResource;
    recordId: unknown;
    newValues: Row;
  }) {
    if (refusingWrites.has(resource.table)) throw new Error(`${resource.table} refused the write`);
    // With the id as the caller spelled it: Postgres would not care, the session keys and the audit do.
    writes.push(`update ${resource.table} ${String(recordId)} ${Object.keys(newValues).join(",")}`);
    const key = this.getPrimaryKey(resource);
    const row = rowsOf(resource.table).find(
      (candidate) => String(candidate[key]) === String(byValue(resource.table, key, recordId)),
    );
    if (row) Object.assign(row, newValues);
  }

  async deleteRecord({ resource, recordId }: { resource: AdminForthResource; recordId: unknown }) {
    writes.push(`delete ${resource.table} ${String(recordId)}`);
    const key = this.getPrimaryKey(resource);
    const rows = rowsOf(resource.table);
    const at = rows.findIndex((candidate) => String(candidate[key]) === String(recordId));
    if (at >= 0) rows.splice(at, 1);
    return true;
  }
}

type Endpoint = { path: string; noAuth?: boolean; handler: (input: unknown) => Promise<unknown> };

type Dialog = (adminUser: unknown, description: string) => Promise<{ ok?: boolean; error?: string }>;
// The plugin's dialog a write asks in (src/stepUp.ts): the person confirms, unless a test opens the real one.
let realDialog: Dialog | null = null;

async function start() {
  const { admin } = await import("./index.js");
  const twoFactor = admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as { verifyAuto: Dialog };
  realDialog = twoFactor.verifyAuto.bind(twoFactor);
  twoFactor.verifyAuto = async () => ({ ok: true });
  const config = admin.config as unknown as {
    databaseConnectors?: Record<string, unknown>;
    customization: { brandNameSlug: string };
    auth: { afterSessionCreated: unknown[] };
    resources: AdminForthResource[];
  };
  config.databaseConnectors = { ...(config.databaseConnectors ?? {}), postgresql: MemoryConnector };
  await admin.discoverDatabases();
  const endpoints = new Map<string, Endpoint>();
  (admin as unknown as { restApi: { registerEndpoints(server: unknown): void } }).restApi.registerEndpoints({
    endpoint: (endpoint: Endpoint) => endpoints.set(endpoint.path, endpoint),
    // @adminforth/mcp's OAuth discovery and token routes sit on the app itself.
    expressApp: { get() {}, post() {} },
  });
  const slug = config.customization.brandNameSlug;
  return {
    admin,
    config,
    endpoints,
    AUTH: `adminforth_${slug}_jwt`,
    PENDING: `adminforth_${slug}_2FaTemporaryJWT`,
    DEVICE: `adminforth_${slug}_${DEVICE_COOKIE}`,
    FIRST: `adminforth_${slug}_${FIRST_PASSWORD_COOKIE}`,
  };
}

let started: ReturnType<typeof start> | null = null;
const harness = () => (started ??= start());

type Jar = Map<string, string>;
interface Reply {
  status: number;
  body: any;
  cookies: Jar;
}

// A terminator on this host forwards each request, unless a test opens the request's context itself.
function call(path: string, options: Parameters<typeof direct>[1] = {}): Promise<Reply> {
  if (auditSource()) return direct(path, options);
  return new Promise((resolve, reject) =>
    auditSources(undefined, trustedProxiesOf({}))(
      { headers: options.headers ?? {}, socket: { remoteAddress: "127.0.0.1" } } as never,
      { setHeader() {} } as never,
      () => void direct(path, options).then(resolve, reject),
    ),
  );
}

// What AdminForth's express wrapper does around a handler, minus the socket.
async function direct(
  path: string,
  { body = {}, jar = new Map(), headers = {} }: { body?: unknown; jar?: Jar; headers?: Record<string, string> } = {},
): Promise<Reply> {
  const { admin, endpoints } = await harness();
  const endpoint = endpoints.get(path);
  assert.ok(endpoint, `no endpoint ${path}`);
  const cookies = [...jar].map(([key, value]) => ({ key, value }));
  const response = {
    headers: [] as [string, string][],
    status: 200,
    setHeader(name: string, value: string) {
      this.headers.push([name, value]);
    },
    setStatus(code: number) {
      this.status = code;
    },
    blobStream() {
      throw new Error("no stream in tests");
    },
  };
  let adminUser: unknown;
  if (!endpoint.noAuth) {
    const extra = { body, query: {}, headers, cookies, requestUrl: path, meta: {}, response };
    const authorized = await admin.auth.authorizeByCookies({ cookies, response, extra } as never);
    if (authorized.status !== "ok") return { status: 401, body: null, cookies: new Map() };
    adminUser = authorized.adminUser;
  }
  const output = await endpoint.handler({
    body,
    query: {},
    headers,
    cookies,
    adminUser,
    response,
    requestUrl: path,
    tr: async (message: string) => message,
    abortSignal: new AbortController().signal,
  });
  const set: Jar = new Map();
  for (const [name, value] of response.headers) {
    if (name.toLowerCase() !== "set-cookie") continue;
    const [pair] = value.split(";");
    const at = pair.indexOf("=");
    if (pair.slice(at + 1)) set.set(pair.slice(0, at), pair.slice(at + 1));
  }
  return { status: response.status, body: output, cookies: set };
}

// RFC 6238 from the stored secret, independent of the plugin's own TOTP library.
function totp(secret: string, at = Date.now()): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  const bits = [...secret.toUpperCase()].map((char) => alphabet.indexOf(char).toString(2).padStart(5, "0")).join("");
  const key = Buffer.from(bits.match(/.{8}/g)!.map((byte) => parseInt(byte, 2)));
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(at / 30_000)));
  const digest = createHmac("sha1", key).update(counter).digest();
  const offset = digest[digest.length - 1] & 0xf;
  return String((digest.readUInt32BE(offset) & 0x7fffffff) % 1_000_000).padStart(6, "0");
}

// A code the plugin cannot accept: not valid in any step near now.
function wrongCode(secret: string): string {
  const valid = new Set([-2, -1, 0, 1, 2].map((step) => totp(secret, Date.now() + step * 30_000)));
  let code = Number(totp(secret));
  while (valid.has(String(code).padStart(6, "0"))) code = (code + 1) % 1_000_000;
  return String(code).padStart(6, "0");
}

const newSecret = () => {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  return [...randomBytes(32)].map((byte) => alphabet[byte % 32]).join("");
};

const PASSWORD = "Correct-Horse-7-Battery";
// The password an account chooses in place of the first one, printed to the log or set in the environment.
const OWN_PASSWORD = "Own-Horse-9-Staple";
let passwordHash: Promise<string> | null = null;

async function account(role: string, secret: string | null = newSecret()) {
  const id = randomUUID();
  const email = `${role}-${id.slice(0, 8)}@example.com`;
  rowsOf("admin_users").push({
    id,
    email,
    role,
    created_at: new Date().toISOString(),
    password_hash: await (passwordHash ??= AdminForth.Utils.generatePasswordHash(PASSWORD)),
    [TWO_FACTOR_SECRET]: secret,
  });
  return { id, email, role, secret };
}

const row = (id: string) => rowsOf("admin_users").find((candidate) => candidate.id === id)!;

function role(name: string, permissions: string[]) {
  rowsOf("admin_roles").push({ name, label: name, permissions });
}

async function sessionOf(user: { id: string; email: string }): Promise<Jar> {
  const { admin, AUTH } = await harness();
  const sessionId = randomUUID();
  sessions.set(`${SESSION_COLLECTION}:${user.id}:${sessionId}`, "{}");
  return new Map([[AUTH, admin.auth.issueJWT({ username: user.email, pk: user.id, sessionId }, "auth", "1h")]]);
}

async function secondStep(user: { email: string }, headers: Record<string, string> = {}, jar: Jar = new Map()) {
  const { PENDING, AUTH } = await harness();
  const first = await call("/login", {
    body: { username: user.email, password: PASSWORD, rememberMe: false },
    headers,
    jar,
  });
  assert.equal(first.status, 200, JSON.stringify(first.body));
  assert.ok(!first.cookies.has(AUTH), "the password alone issued a session");
  assert.ok(first.cookies.get(PENDING), "no second step was started");
  return { redirectTo: first.body.redirectTo as string, jar: new Map([[PENDING, first.cookies.get(PENDING)!]]) };
}

const payloadOf = (jwt: string) => JSON.parse(Buffer.from(jwt.split(".")[1], "base64url").toString());

// AdminForth's refusal of a show or edit read that does not name exactly one record by its key.
const SHOW_NAMES_ONE_RECORD = "Show and edit requests take exactly one eq filter per primary key column";

test.before(async () => {
  role("security_admin", [WILDCARD]);
  const { config } = await harness();
  for (const seeded of seedRoleGrants(catalogInputFromConfig(config as never))) role(seeded.name, seeded.permissions);
});

test("signing in takes a code: none and a wrong one are refused, one computed from the stored secret passes", async () => {
  const { AUTH } = await harness();
  const boss = await account("security_admin");
  const { redirectTo, jar } = await secondStep(boss);
  assert.equal(redirectTo, "/confirm2fa");
  assert.equal((await call("/check_auth", { jar })).status, 401, "a pending second step already opens the console");

  for (const [what, body] of [
    ["no code", {}],
    ["a wrong code", { code: wrongCode(boss.secret!) }],
  ] as const) {
    const refused = await call(CONFIRM_LOGIN_PATH, { body, jar });
    assert.equal(refused.status, 403, what);
    assert.ok(!refused.cookies.has(AUTH), `${what} opened a session`);
  }

  const stored = () => [...sessions.keys()].filter((key) => key.startsWith(`${SESSION_COLLECTION}:${boss.id}:`));
  assert.deepEqual(stored(), [], "the password step or a refused code recorded a session");
  const passed = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(boss.secret!) }, jar });
  assert.equal(passed.status, 200, JSON.stringify(passed.body));
  assert.equal(passed.body.allowedLogin, true);
  // Password, then the code, then user-sessions records the session the cookie names; check_auth needs that record.
  assert.deepEqual(stored(), [`${SESSION_COLLECTION}:${boss.id}:${payloadOf(passed.cookies.get(AUTH)!).sessionId}`]);
  assert.equal((await call("/check_auth", { jar: new Map([[AUTH, passed.cookies.get(AUTH)!]]) })).status, 200);
});

test("no account may skip setting up a factor", async () => {
  const { AUTH } = await harness();
  const fresh = await account("operator", null);
  const { redirectTo, jar } = await secondStep(fresh);
  assert.equal(redirectTo, "/setup2fa");
  assert.equal((await call("/plugin/twofa/skip-allow", { jar })).body.skipAllowed, false);
  const skipped = await call(CONFIRM_LOGIN_PATH, { body: { skip: true }, jar });
  assert.equal(skipped.status, 403);
  assert.ok(!skipped.cookies.has(AUTH), "skipping opened a session");
  assert.equal(row(fresh.id)[TWO_FACTOR_SECRET], null);

  const plugin = (await harness()).config.resources
    .find((resource) => resource.resourceId === "admin_users")!
    .plugins!.find((candidate) => candidate.constructor.name === "TwoFactorsAuthPlugin") as unknown as {
    options: object;
  };
  // No usersFilterToApply or usersFilterToAllowSkipSetup: nothing exempts an account or offers a skip.
  assert.deepEqual(Object.keys(plugin.options).sort(), [
    "customBrandPrefix",
    "stepUpMfaGracePeriodSeconds",
    "timeStepWindow",
    "totpRateLimit",
    "totpSetupValidityPeriod",
    "twoFaSecretFieldName",
  ]);
});

// The printed password only sets the account's own; the sign-in with that one sets up the authenticator.
test("the bootstrap security admin sets its own password at its first sign-in, then sets up a factor at the next", async () => {
  const created: Row[] = [];
  const password = randomBytes(12).toString("hex");
  await bootstrapAdminUser({
    users: {
      count: async () => 0,
      create: async (record) => {
        created.push(record as unknown as Row);
        return { ok: true };
      },
      audit: async () => ({ ok: true }),
    },
    environment: { ADMINFORTH_BOOTSTRAP_EMAIL: "owner@example.com", ADMINFORTH_BOOTSTRAP_PASSWORD: password },
    hashPassword: AdminForth.Utils.generatePasswordHash,
  });
  const id = randomUUID();
  rowsOf("admin_users").push({ ...created[0], id, created_at: new Date().toISOString() });

  const { PENDING, AUTH, FIRST } = await harness();
  const signIn = await call("/login", { body: { username: "owner@example.com", password, rememberMe: false } });
  assert.deepEqual(
    [signIn.body.redirectTo, signIn.cookies.has(PENDING), signIn.cookies.has(AUTH)],
    [SET_PASSWORD_PAGE, false, false],
  );
  const own = await call(FIRST_PASSWORD_PATH, {
    body: { password: OWN_PASSWORD },
    jar: new Map([[FIRST, signIn.cookies.get(FIRST)!]]),
  });
  assert.deepEqual([own.status, own.body], [200, { ok: true }]);
  assert.equal(
    (await call("/login", { body: { username: "owner@example.com", password, rememberMe: false } })).status,
    401,
    "the printed password still signs in",
  );

  const first = await call("/login", {
    body: { username: "owner@example.com", password: OWN_PASSWORD, rememberMe: false },
  });
  assert.equal(first.body.redirectTo, "/setup2fa");
  assert.ok(
    !first.cookies.has(AUTH) && !first.cookies.has(FIRST),
    "a session or a second password step before the authenticator",
  );
  const jar = new Map([[PENDING, first.cookies.get(PENDING)!]]);
  const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  // The authenticator entry names the deployment from its mode, never from brandName.
  assert.equal(setup.issuer, "Fiatless Testnet");
  assert.match(setup.newSecret, /^[A-Z2-7]{32}$/);

  const confirmed = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(setup.newSecret) }, jar });
  assert.equal(confirmed.body.allowedLogin, true);
  assert.ok(confirmed.cookies.get(AUTH));
  assert.equal(row(id)[TWO_FACTOR_SECRET], setup.newSecret);
  const next = await call("/login", {
    body: { username: "owner@example.com", password: OWN_PASSWORD, rememberMe: false },
  });
  assert.equal(next.body.redirectTo, "/confirm2fa");

  // The page is a sign-in step: no console chrome, so outside the permission catalog.
  const { config } = await harness();
  const pages = (
    config.customization as unknown as {
      customPages: { path: string; component: { file: string; meta?: Record<string, unknown> } }[];
    }
  ).customPages;
  assert.deepEqual(
    pages
      .filter((page) => page.path === SET_PASSWORD_PAGE)
      .map((page) => [page.component.file, page.component.meta?.sidebarAndHeader]),
    [["@@/pages/SetPassword.vue", "none"]],
  );
});

test("a session needs a factor on record: one from before enrolment or before a reset is refused", async () => {
  const user = await account("operator", null);
  const jar = await sessionOf(user);
  assert.equal(
    (await call("/check_auth", { jar })).status,
    401,
    "a session with no factor on record opened the console",
  );
  row(user.id)[TWO_FACTOR_SECRET] = newSecret();
  assert.equal((await call("/check_auth", { jar })).status, 200);
  row(user.id)[TWO_FACTOR_SECRET] = null;
  assert.equal((await call("/check_auth", { jar })).status, 401, "clearing the factor left the session open");
});

test("the authenticator entry names the deployment, and an unreadable mode reads as testnet", () => {
  assert.equal(twoFactorOptions("mainnet").customBrandPrefix, "Fiatless Mainnet");
  assert.equal(twoFactorOptions("testnet").customBrandPrefix, "Fiatless Testnet");
  for (const unreadable of [undefined, "", "Fiatless mainnet", 1]) {
    assert.equal(twoFactorOptions(unreadable).customBrandPrefix, "Fiatless Testnet", String(unreadable));
  }
});

test("the second step answers only after the session is recorded, with the request that made it", async () => {
  const { config } = await harness();
  const recorded: { pk: unknown; extra?: { headers?: Record<string, string> } }[] = [];
  const hook = async ({ pk, extra }: { pk: unknown; extra?: { headers?: Record<string, string> } }) => {
    await new Promise((resolve) => setTimeout(resolve, 30));
    recorded.push({ pk, extra });
  };
  config.auth.afterSessionCreated.push(hook);
  try {
    const user = await account("operator");
    const { jar } = await secondStep(user);
    const passed = await call(CONFIRM_LOGIN_PATH, {
      body: { code: totp(user.secret!) },
      jar,
      headers: { "user-agent": "second-factor-test" },
    });
    assert.equal(passed.body.allowedLogin, true);
    assert.equal(recorded.length, 1, "the answer went out before the session was recorded");
    assert.equal(recorded[0].pk, user.id);
    assert.equal(recorded[0].extra?.headers?.["user-agent"], "second-factor-test");

    config.auth.afterSessionCreated.push(async () => {
      throw new Error("the session store is down");
    });
    const next = await secondStep(user);
    await assert.rejects(
      call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!, Date.now() + 30_000) }, jar: next.jar }),
      /session store is down/,
    );
  } finally {
    config.auth.afterSessionCreated.splice(config.auth.afterSessionCreated.indexOf(hook));
  }
});

// An account that only looks around, a stolen one included, leaves a trace too.
test("a completed sign-in writes one Signed in row as its account, by e-mail, id and role; a password or a refused code writes none", async (t) => {
  const { AUTH, DEVICE } = await harness();
  const user = await account("operator");
  const signIns = () =>
    rowsOf("audit_events").filter(
      (event) => event.action === "admin_console.admin_users.sign_in" && event.target_id === user.id,
    );
  const { jar } = await secondStep(user);
  assert.equal((await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(user.secret!) }, jar })).status, 403);
  assert.equal(signIns().length, 0, "a password, or a refused code, was audited as a sign-in");
  // Through auditSources, as index.ts mounts it before every route: the row names the request's address and browser.
  const passed = await new Promise<Reply>((resolve, reject) =>
    auditSources()(
      { headers: { "user-agent": "sign-in-test" }, socket: { remoteAddress: "203.0.113.5" } } as never,
      { setHeader() {} } as never,
      () => void call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!) }, jar }).then(resolve, reject),
    ),
  );
  assert.equal(passed.body.allowedLogin, true, JSON.stringify(passed.body));
  assert.deepEqual(
    signIns().map((event) => [event.actor_type, event.actor_id, event.target_type, event.metadata]),
    [["admin_user", user.email, "admin_user", { actor_role: "operator", actor_account_id: user.id }]],
  );
  assert.deepEqual(
    signIns().map((event) => [event.source_ip, event.user_agent, typeof event.request_id]),
    [["203.0.113.5", "sign-in-test", "string"]],
  );
  const { sessionId } = payloadOf(passed.cookies.get(AUTH)!);
  assert.ok(!JSON.stringify(signIns()).includes(sessionId), "the row names the session");

  // A trail that refuses the row ends no sign-in: whoever signs in next must be able to see why.
  const logged = t.mock.method(console, "error", () => {});
  refusingWrites.add("audit_events");
  try {
    const next = await secondStep(user);
    const again = await call(CONFIRM_LOGIN_PATH, {
      body: { code: totp(user.secret!, Date.now() + 30_000) },
      jar: next.jar,
    });
    assert.equal(again.body.allowedLogin, true, JSON.stringify(again.body));
    assert.ok(again.cookies.get(AUTH) && again.cookies.get(DEVICE), "a refused audit row ended the sign-in");
  } finally {
    refusingWrites.delete("audit_events");
  }
  assert.equal(signIns().length, 1);
  assert.ok(
    logged.mock.calls.some((call) => String(call.arguments[0]) === `a sign-in of ${user.id} was not audited`),
    "the unaudited sign-in left no log line",
  );
});

// The passkey routes (registrationOptions, deletePasskey) and the passkey sign-in skip the code: none is registered.
test("a signed-in session checks a code only at the step-up's fence: the plugin keeps the sign-in's steps and the step-up's", async () => {
  const { endpoints } = await harness();
  const registered = [...endpoints.keys()].filter((path) => /^\/plugin\/(twofa|passkeys)\//.test(path));
  assert.deepEqual(registered.sort(), [...SIGN_IN_PATHS, ...STEP_UP_DIALOG_PATHS, ...STEP_UP_WRITE_PATHS].sort());
  // Steps of a sign-in in progress, before any session: only the confirm step checks a code, under the account's limit.
  for (const path of SIGN_IN_PATHS) assert.equal(endpoints.get(path)!.noAuth, true, path);
  // The code dialog's reads, its code check and its answer need a session: the check spends each code once.
  for (const path of [...STEP_UP_DIALOG_PATHS, ...STEP_UP_WRITE_PATHS])
    assert.notEqual(endpoints.get(path)!.noAuth, true, path);
});

test("codes are limited per account, whatever client address a request claims", async () => {
  const user = await account("operator");
  const { jar } = await secondStep(user);
  for (let attempt = 1; attempt <= 10; attempt += 1) {
    const reply = await call(CONFIRM_LOGIN_PATH, {
      body: { code: wrongCode(user.secret!) },
      jar,
      headers: { "x-forwarded-for": `8.8.${attempt}.8` },
    });
    assert.equal(reply.status, 403, `attempt ${attempt}`);
  }
  const blocked = await call(CONFIRM_LOGIN_PATH, {
    body: { code: totp(user.secret!) },
    jar,
    headers: { "x-forwarded-for": "9.9.9.9" },
  });
  assert.equal(blocked.status, 429, "an eleventh code was tried");

  const other = await account("operator");
  const unaffected = await secondStep(other);
  assert.equal(
    (await call(CONFIRM_LOGIN_PATH, { body: { code: totp(other.secret!) }, jar: unaffected.jar })).body.allowedLogin,
    true,
  );
});

test("only refused codes count: an account that signs in often keeps its ten tries", async () => {
  const user = await account("operator");
  // Three sign-ins on rising steps inside the plugin's window, so each code is spent once.
  for (const step of [-1, 0, 1]) {
    const { jar } = await secondStep(user);
    const passed = await call(CONFIRM_LOGIN_PATH, {
      body: { code: totp(user.secret!, Date.now() + step * 30_000) },
      jar,
    });
    assert.equal(passed.body.allowedLogin, true, `the sign-in at step ${step}`);
  }
  const { jar } = await secondStep(user);
  for (let attempt = 1; attempt <= 10; attempt += 1) {
    assert.equal(
      (await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(user.secret!) }, jar })).status,
      403,
      `refused code ${attempt}`,
    );
  }
  assert.equal(
    (await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(user.secret!) }, jar })).status,
    429,
    "an eleventh code was tried",
  );
});

test("the refused code that takes an account's last try writes one audit row, the console's, naming the account", async () => {
  const locks = (id: string) =>
    rowsOf("audit_events").filter(
      (event) => event.action === "admin_console.admin_users.twofa_locked" && event.target_id === id,
    );
  const user = await account("operator");
  const { jar } = await secondStep(user);
  for (let attempt = 1; attempt <= 9; attempt += 1) {
    assert.equal((await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(user.secret!) }, jar })).status, 403);
  }
  assert.equal(locks(user.id).length, 0, "nine refused codes were audited as a lock");
  assert.equal((await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(user.secret!) }, jar })).status, 403);
  assert.equal(locks(user.id).length, 1, "the tenth refused code locked the account unaudited");
  const [lock] = locks(user.id);
  assert.equal(lock.actor_type, "admin_user");
  assert.equal(lock.actor_id, CODE_LIMIT_ACTOR);
  assert.equal(lock.target_type, "admin_user");
  assert.equal((await call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!) }, jar })).status, 429);
  assert.equal(locks(user.id).length, 1, "a try while locked was audited again");

  // A tenth try that is right locks nothing.
  const other = await account("operator");
  const pending = await secondStep(other);
  for (let attempt = 1; attempt <= 9; attempt += 1) {
    await call(CONFIRM_LOGIN_PATH, { body: { code: wrongCode(other.secret!) }, jar: pending.jar });
  }
  assert.equal(
    (await call(CONFIRM_LOGIN_PATH, { body: { code: totp(other.secret!) }, jar: pending.jar })).body.allowedLogin,
    true,
  );
  assert.equal(locks(other.id).length, 0, "a sign-in on the last try was audited as a lock");
});

const from = (address: string) => ({ "x-forwarded-for": address });
const signIn = (username: string, password: string, address: string) =>
  call("/login", { body: { username, password, rememberMe: false }, headers: from(address) });
const holdsOf = (target: string) =>
  rowsOf("audit_events").filter(
    (event) => event.action === "admin_console.admin_users.login_throttled" && event.target_id === target,
  );

test("passwords: an address that fails five times at an account waits, and the right one from another address passes", async () => {
  const user = await account("operator");
  for (let failure = 1; failure <= 5; failure += 1) {
    const refused = await signIn(user.email, "Wrong-Guess-0001", "8.8.4.7");
    assert.equal(refused.status, 401);
    assert.equal(refused.body.error, "Invalid username or password", `failure ${failure}`);
  }
  const held = await signIn(user.email, PASSWORD, "8.8.4.7");
  assert.equal(held.status, 401);
  assert.equal(held.body.error, "Too many failed sign-ins. Try again in 15 min.");
  assert.equal(held.cookies.size, 0, "a held try started a second step");
  assert.equal((await secondStep(user, from("9.9.9.9"))).redirectTo, "/confirm2fa");
});

test("passwords: from a peer that is no trusted proxy, the address a client writes is ignored and spreads no guesses", async () => {
  const user = await account("operator");
  const untrusted = (claimed: string, password: string) =>
    new Promise<Reply>((resolve, reject) =>
      auditSources(undefined, trustedProxiesOf({}))(
        { headers: {}, socket: { remoteAddress: "198.51.100.9" } } as never,
        { setHeader() {} } as never,
        () => void signIn(user.email, password, claimed).then(resolve, reject),
      ),
    );
  for (let failure = 1; failure <= 5; failure += 1) {
    assert.equal((await untrusted(`8.8.5.${failure}`, "Wrong-Guess-0002")).status, 401, `failure ${failure}`);
  }
  const held = await untrusted("8.8.5.6", PASSWORD);
  assert.equal(held.body.error, "Too many failed sign-ins. Try again in 15 min.");
});

test("passwords: ten failures from anywhere hold every browser but one that completed a sign-in, and each hold is audited without the password", async (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: Date.now() });
  const { DEVICE } = await harness();
  const user = await account("operator");
  const password = await secondStep(user, from("8.8.4.8"));
  assert.equal(password.jar.has(DEVICE), false, "the password alone marked the browser");
  const signedIn = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!) }, jar: password.jar });
  const device = new Map([[DEVICE, signedIn.cookies.get(DEVICE)!]]);
  assert.ok(device.get(DEVICE), "a full sign-in left no device cookie");
  const marked = payloadOf(device.get(DEVICE)!);
  assert.equal(marked.account, user.email);
  assert.equal(marked.exp - marked.iat, DEVICE_FOR / 1000);

  for (let failure = 1; failure <= 9; failure += 1) {
    assert.equal((await signIn(user.email, "Guessed-Password-0451", `1.0.0.${failure}`)).status, 401);
  }
  assert.equal(holdsOf(user.id).length, 0, "failures below both limits were audited as a hold");
  assert.equal((await signIn(user.email, "Guessed-Password-0451", "1.0.0.10")).status, 401);
  assert.equal(holdsOf(user.id).length, 1, "the tenth failure held the account unaudited");
  const [hold] = holdsOf(user.id);
  assert.equal(hold.actor_type, "admin_user");
  assert.equal(hold.actor_id, LOGIN_LIMIT_ACTOR);
  assert.equal(hold.target_type, "admin_user");
  assert.deepEqual(hold.metadata, {
    ip: "1.0.0.10",
    address_failures: 1,
    account_failures: 10,
    wait_seconds: 1,
    actor_role: null,
  });

  const elsewhere = await signIn(user.email, PASSWORD, "9.9.9.50");
  assert.equal(elsewhere.body.error, "Too many failed sign-ins. Try again in 1 s.");
  assert.equal(holdsOf(user.id).length, 1, "a held try was audited");
  // The cookie alone carries the trust: from a new address, and with no count of it kept, so a restart keeps it.
  assert.equal(
    (await secondStep(user, from("9.9.9.51"), device)).redirectTo,
    "/confirm2fa",
    "the owner's browser was held",
  );
  assert.equal(
    (await signIn(user.email, PASSWORD, "8.8.4.8")).body.error,
    "Too many failed sign-ins. Try again in 1 s.",
    "an address the owner used skipped the wait without the browser's cookie",
  );
  const other = await account("operator");
  const otherSignIn = await call(CONFIRM_LOGIN_PATH, {
    body: { code: totp(other.secret!) },
    jar: (await secondStep(other)).jar,
  });
  const forged = (await harness()).admin.auth.issueJWT({ account: user.email, id: "forged" }, "auth", "1h");
  for (const [what, value] of [
    ["another account's", otherSignIn.cookies.get(DEVICE)!],
    ["an auth token as a", forged],
  ]) {
    assert.ok(value, what);
    const refused = await call("/login", {
      body: { username: user.email, password: PASSWORD, rememberMe: false },
      headers: from("9.9.9.52"),
      jar: new Map([[DEVICE, value]]),
    });
    assert.equal(
      refused.body.error,
      "Too many failed sign-ins. Try again in 1 s.",
      `${what} device cookie skipped the wait`,
    );
  }
  t.mock.timers.tick(1_000);
  assert.equal((await secondStep(user, from("9.9.9.50"))).redirectTo, "/confirm2fa", "the wait outlasted itself");
  assert.doesNotMatch(JSON.stringify(rowsOf("audit_events")), /Guessed-Password-0451/);
});

test("passwords: a name no account has is limited the same way; its holds write no audit row, only a log line without the typed name", async (t) => {
  const logged = t.mock.method(console, "log", () => {});
  const rows = rowsOf("audit_events").length;
  // Each new name gets 5 free tries: without this, rotating names writes one append-only row per 5 requests.
  for (let name = 1; name <= 3; name += 1) {
    const typed = `Typed-Password-${randomUUID().slice(0, 8)}`;
    for (let failure = 1; failure <= 5; failure += 1) {
      assert.equal((await signIn(typed, "Wrong-Guess-0002", "8.8.4.9")).body.error, "Invalid username or password");
    }
    assert.equal(
      (await signIn(typed, "Wrong-Guess-0002", "8.8.4.9")).body.error,
      "Too many failed sign-ins. Try again in 15 min.",
    );
    assert.doesNotMatch(JSON.stringify(logged.mock.calls), new RegExp(typed, "i"));
  }
  assert.equal(rowsOf("audit_events").length, rows, "a hold on a name no account has wrote an audit row");
  const lines = logged.mock.calls.map((call) => String(call.arguments[0])).filter((line) => line.includes("8.8.4.9"));
  assert.deepEqual(lines, Array(3).fill("sign-ins held back for a name no account has, from 8.8.4.9, for 900 s"));
});

// AdminForth reads a forwarded IPv6 address with any zone text after "%", which a client writes.
test("passwords: a hold's log line escapes the control and bidi characters of an address a client wrote", async (t) => {
  const logged = t.mock.method(console, "log", () => {});
  const typed = `Typed-Password-${randomUUID().slice(0, 8)}`;
  const address = "2001:4860:4860::8888%\u{C2}\u{9B}31mFORGED\u{E2}\u{80}\u{AE}\u{202E}x\u{2066}y\u{2069}";
  for (let failure = 1; failure <= 5; failure += 1) await signIn(typed, "Wrong-Guess-0005", address);
  const lines = logged.mock.calls.map((call) => String(call.arguments[0])).filter((line) => line.includes("FORGED"));
  assert.deepEqual(lines, [
    "sign-ins held back for a name no account has, from 2001:4860:4860::8888%\u{C2}\\u009b31mFORGED\u{E2}\\u0080\u{AE}\\u202ex\\u2066y\\u2069, for 900 s",
  ]);
});

// The limits keep each address in memory, so a longer one than any client's would grow them: it counts as none.
test("passwords: an address longer than a client's is counted as no address, and its hold says so", async (t) => {
  const logged = t.mock.method(console, "log", () => {});
  const typed = `Typed-Password-${randomUUID().slice(0, 8)}`;
  const zone = (failure: number) => `2001:4860:4860::8888%${String(failure).padEnd(4_000, "z")}`;
  for (let failure = 1; failure <= 5; failure += 1) await signIn(typed, "Wrong-Guess-0006", zone(failure));
  assert.equal(
    (await signIn(typed, "Wrong-Guess-0006", zone(6))).body.error,
    "Too many failed sign-ins. Try again in 15 min.",
    "each long address was counted on its own",
  );
  assert.deepEqual(
    logged.mock.calls.map((call) => String(call.arguments[0])).filter((line) => line.includes("no address")),
    ["sign-ins held back for a name no account has, from no address, for 900 s"],
  );
});

test("passwords: a name no account has costs one password check, as a wrong password does, so timing tells neither apart", async (t) => {
  const user = await account("operator");
  const checked = t.mock.method(AdminForth.Utils, "verifyPassword");
  const typed = `nobody-${randomUUID().slice(0, 8)}@example.com`;
  assert.equal((await signIn(typed, "Wrong-Guess-0003", "8.8.4.12")).body.error, "Invalid username or password");
  assert.deepEqual(
    checked.mock.calls.map((call) => call.arguments[0]),
    ["Wrong-Guess-0003"],
  );
  checked.mock.resetCalls();
  assert.equal((await signIn(user.email, "Wrong-Guess-0003", "8.8.4.12")).status, 401);
  assert.equal(checked.mock.callCount(), 0, "a real account's wrong password paid for a second check");
});

// As index.ts serves the console: its JSON parser, AdminForth's server around every route, then its failure answer.
// One server for the file, as serve() registers every route again.
let server: Server | null = null;
after(() => server?.close());
async function post(path: string, body: string, headers: Record<string, string> = {}): Promise<[number, any]> {
  if (!server) {
    const [{ admin }, { answerFailures, parseJsonBodies }] = await Promise.all([harness(), import("./index.js")]);
    const app = express();
    parseJsonBodies(app);
    admin.express.serve(app);
    answerFailures(app);
    server = app.listen(0, "127.0.0.1");
    await once(server, "listening");
  }
  const reply = await fetch(`http://127.0.0.1:${(server.address() as AddressInfo).port}/admin/adminapi/v1${path}`, {
    method: "POST",
    headers: { "content-type": "application/json", ...headers },
    body,
  });
  const text = await reply.text();
  return [reply.status, reply.headers.get("content-type")?.startsWith("application/json") ? JSON.parse(text) : text];
}
const postLogin = (body: string, headers: Record<string, string> = {}) => post("/login", body, headers);

// undefined leaves the field out.
const login = (username: unknown, password: unknown, address: string) =>
  postLogin(JSON.stringify({ username, password, rememberMe: false }), from(address));

// The hash threw on such a password for real names only; AdminForth's server now refuses it first, so this uses it.
test("passwords: a name or password that is not text gets one answer for any name, and costs no try", async () => {
  const user = await account("operator");
  const nobody = `nobody-${randomUUID().slice(0, 8)}@example.com`;
  // Text reaches the lookup on this server.
  assert.deepEqual(await login(user.email, "Wrong-Guess-0004", "8.8.5.1"), [
    401,
    { error: "Invalid username or password" },
  ]);
  let at = 1;
  for (const value of [0, true, { $ne: "" }, [PASSWORD], null, undefined]) {
    // A name that is not text, carrying the name where the type can.
    const shaped = (name: string) =>
      Array.isArray(value) ? [name] : value && typeof value === "object" ? { $eq: name } : value;
    for (const [known, unknown] of [
      [
        [user.email, value],
        [nobody, value],
      ],
      [
        [shaped(user.email), PASSWORD],
        [shaped(nobody), PASSWORD],
      ],
    ]) {
      const answers = [
        await login(known[0], known[1], `8.8.5.${(at += 1)}`),
        await login(unknown[0], unknown[1], `8.8.5.${(at += 1)}`),
      ];
      assert.equal(answers[0][0], 400, JSON.stringify(known));
      assert.deepEqual(answers[0], answers[1], JSON.stringify(known));
    }
  }
  // Refused before the password check, so not counted: the right password from that address still signs in.
  for (let failure = 1; failure <= 5; failure += 1) await login(user.email, { $ne: "" }, "8.8.6.1");
  const [status, body] = await login(user.email, PASSWORD, "8.8.6.1");
  assert.deepEqual([status, body.redirectTo], [200, "/confirm2fa"]);
});

// A NUL used to reach PostgreSQL, whose refusal answered 500 and logged the driver's error.
test("passwords: a name holding a control character gets the wrong-password answer for any name, with no lookup", async (t) => {
  const user = await account("operator");
  const nobody = `nobody-${randomUUID().slice(0, 8)}@example.com`;
  const checked = t.mock.method(AdminForth.Utils, "verifyPassword");
  let at = 0;
  // Inside the name: the e-mail column trims padding before the check (resources/adminuser.ts).
  const holding = (name: string, control: string) => name.replace("@", `${control}@`);
  for (const control of ["\u0000", "\u001b[2K", "\n", "\u007f", "\u009b"]) {
    const known = await login(holding(user.email, control), PASSWORD, `8.8.7.${(at += 1)}`);
    assert.deepEqual(known, [401, { error: "Invalid username or password" }], JSON.stringify(control));
    assert.deepEqual(
      await login(holding(nobody, control), PASSWORD, `8.8.7.${(at += 1)}`),
      known,
      JSON.stringify(control),
    );
  }
  assert.equal(checked.mock.callCount(), 0, "a name holding a control character was looked up");
});

// The limits keep each tried name in memory, so a name no account's e-mail can be (its column holds 255) is never counted.
test("passwords: a name longer than any account's e-mail gets the wrong-password answer, uncounted and with no lookup", async (t) => {
  const checked = t.mock.method(AdminForth.Utils, "verifyPassword");
  const long = `${"n".repeat(99_000)}@example.com`;
  for (let failure = 1; failure <= 6; failure += 1) {
    assert.deepEqual(await login(long, PASSWORD, "8.8.8.1"), [401, { error: "Invalid username or password" }]);
  }
  assert.equal(checked.mock.callCount(), 0, "a name longer than any account's e-mail was looked up");
  const longest = `${"n".repeat(255 - "@example.com".length)}@example.com`;
  for (let failure = 1; failure <= 5; failure += 1) await login(longest, PASSWORD, "8.8.8.2");
  assert.equal(
    (await login(longest, PASSWORD, "8.8.8.2"))[1].error,
    "Too many failed sign-ins. Try again in 15 min.",
    "a name of 255 characters was not counted",
  );
});

test("a body that is not JSON answers 400, one over the limit 413, and nothing of either reaches the log", async (t) => {
  const printed = (["log", "error", "warn", "info"] as const).map((level) => t.mock.method(console, level, () => {}));
  const typed = `Typed-Password-${randomUUID().slice(0, 8)}`;
  for (const body of [
    `{"username":"owner@example.com","password":"${typed}"`,
    `\u001b[2K\u001b[1A\u001b[31m${typed}`,
    `x\n2026-12-15T22:00:00Z INFO ${typed}`,
  ]) {
    assert.deepEqual(await postLogin(body), [400, { error: "The request body is not valid JSON." }], body);
  }
  assert.deepEqual(await postLogin(JSON.stringify({ username: "owner@example.com", password: typed.repeat(9_000) })), [
    413,
    { error: "The request body is too large." },
  ]);
  assert.deepEqual(
    printed.flatMap((level) => level.mock.calls.map((call) => call.arguments)),
    [],
    "a refused body was logged",
  );
});

// PostgreSQL quotes a value it cannot read as a uuid, and any signed-in role can send one to AdminForth's record read.
test("a request with a value PostgreSQL cannot read answers 400 without detail, and its error reaches the log escaped, on one line, bidi controls too", async (t) => {
  const printed = t.mock.method(console, "error", () => {});
  const jar = await sessionOf(await account("security_admin"));
  const forged =
    "\u001b[31mX\n2026-12-16T00:00:00Z INFO forged \u{202E}derorf\u{202C} \u{2066}y\u{2069} x\u{2028}z\u{2029}";
  const [status, body] = await post(
    "/get_resource_data",
    JSON.stringify({
      resourceId: "admin_users",
      source: "show",
      filters: [{ field: "id", operator: "eq", value: forged }],
      sort: [],
      limit: 1,
      offset: 0,
    }),
    { cookie: [...jar].map(([name, value]) => `${name}=${value}`).join("; ") },
  );
  assert.deepEqual([status, body], [400, { error: "A value in the request is not the id or the date it should be." }]);
  const lines = printed.mock.calls.map((call) => call.arguments.join(" "));
  assert.equal(lines.length, 1, lines.join("\n---\n"));
  assert.match(lines[0], /^request failed: .*invalid input syntax for type uuid/);
  assert.match(lines[0], /forged \\u202ederorf\\u202c \\u2066y\\u2069 x\\u2028z\\u2029/);
  assert.doesNotMatch(
    lines[0],
    /[\p{Cc}\p{Bidi_Control}\p{Zl}\p{Zp}]/u,
    "a control, bidi or line-separator character from the request reached the log raw",
  );
});

test("only a value PostgreSQL cannot read is the request's fault: any other failure answers 500, without detail", async (t) => {
  t.mock.method(console, "error", () => {});
  const { answerFailures } = await import("./index.js");
  const app = express();
  app.get("/:code", (req) => {
    throw Object.assign(new Error('relation "secret" does not exist'), { code: req.params.code });
  });
  answerFailures(app);
  const failing = app.listen(0, "127.0.0.1");
  t.after(() => failing.close());
  await once(failing, "listening");
  const answers: Record<string, number> = {};
  for (const code of ["22P02", "22007", "22008", "22009", "42P01", "08006", "22012"]) {
    const reply = await fetch(`http://127.0.0.1:${(failing.address() as AddressInfo).port}/${code}`);
    answers[code] = reply.status;
    assert.ok(!(await reply.text()).includes("secret"), code);
  }
  const refused = { "22P02": 400, "22007": 400, "22008": 400, "22009": 400 };
  assert.deepEqual(answers, { ...refused, "42P01": 500, "08006": 500, "22012": 500 });
});

// The field names come from the request body: AdminForth refuses one no column has only after the hooks.
test("an account change's log line names its fields escaped, on one line", async (t) => {
  const logged = t.mock.method(console, "log", () => {});
  const boss = await account("security_admin");
  const member = await account("observer");
  const changed = call("/update_record", {
    jar: await sessionOf(boss),
    body: { resourceId: "admin_users", recordId: member.id, record: { role: "operator", "x‮Y\nZ": 1 } },
  });
  await assert.rejects(changed, /such column not found/);
  assert.deepEqual(
    logged.mock.calls.map((call) => call.arguments.join(" ")).filter((line) => line.startsWith("Updating user")),
    ["Updating user: role, x\\u202eY\\u000aZ"],
  );
});

test("passwords: a new or changed one needs 12 characters; a shorter one already stored still signs in", async () => {
  const boss = await account("security_admin");
  const jar = await sessionOf(boss);
  const create = (email: string, password: string) =>
    call("/create_record", {
      jar,
      body: { resourceId: "admin_users", requiredColumnsToSkip: [], record: { email, role: "observer", password } },
    });
  const short = await create("short@example.com", "Abcdefghi12");
  assert.match(short.body.error ?? "", /"password" must not be shorter than 12 characters/);
  assert.ok(!rowsOf("admin_users").some((candidate) => candidate.email === "short@example.com"));
  const created = await create("twelve@example.com", "Abcdefghij12");
  assert.equal(created.body.ok, true, JSON.stringify(created.body));
  // The uppercase, lowercase and digit rule still holds at any length.
  assert.match(
    (await create("lower@example.com", "abcdefghij12")).body.error ?? "",
    /uppercase letter, a lowercase letter and a digit/,
  );

  const member = await account("operator");
  const change = (password: string) =>
    call("/update_record", { jar, body: { resourceId: "admin_users", recordId: member.id, record: { password } } });
  const before = row(member.id).password_hash;
  assert.match((await change("Abcdefghi12")).body.error ?? "", /"password" must not be shorter than 12 characters/);
  assert.equal(row(member.id).password_hash, before, "an 11-character password was stored");
  assert.equal((await change("Abcdefghij12")).body.ok, true);
  assert.notEqual(row(member.id).password_hash, before);
  assert.equal((await signIn(member.email, "Abcdefghij12", "8.8.4.10")).status, 200);

  const id = randomUUID();
  rowsOf("admin_users").push({
    id,
    email: `legacy-${id.slice(0, 8)}@example.com`,
    role: "operator",
    created_at: new Date().toISOString(),
    password_hash: await AdminForth.Utils.generatePasswordHash("Legacy-Pw1"),
    [TWO_FACTOR_SECRET]: newSecret(),
  });
  assert.equal(
    (await signIn(`legacy-${id.slice(0, 8)}@example.com`, "Legacy-Pw1", "8.8.4.11")).body.redirectTo,
    "/confirm2fa",
  );
});

test("a correct code whose value is below 100000 signs in: codes are checked by RFC 6238, which zero-pads", async (t) => {
  // Found by search: here the code's untruncated value is 73168, which notp 2.0.3 (plugin 7.4.3 and before) expected as "73168".
  const secret = "UYYQVKBTIRHIJKMBZQZXCPH3DDHGMK22";
  const at = Date.parse("2026-11-17T12:00:15Z");
  assert.equal(totp(secret, at), "073168");
  assert.equal(totpCode(secret, Math.floor(at / 30_000)), "073168");
  t.mock.timers.enable({ apis: ["Date"], now: at });

  const user = await account("operator", secret);
  const unpadded = await call(CONFIRM_LOGIN_PATH, { body: { code: "73168" }, jar: (await secondStep(user)).jar });
  assert.equal(unpadded.body.error, WRONG_CODE);
  const passed = await call(CONFIRM_LOGIN_PATH, { body: { code: "073168" }, jar: (await secondStep(user)).jar });
  assert.equal(passed.body.allowedLogin, true, JSON.stringify(passed.body));
  // Spent like any code: the same one is refused until the next step.
  const again = await call(CONFIRM_LOGIN_PATH, { body: { code: "073168" }, jar: (await secondStep(user)).jar });
  assert.equal(again.body.error, REPLAYED_CODE);
});

// The plugin's own check stands in for one that disagrees with the fence: it passes any code it is asked about.
test("a code the replay fence cannot spend is refused before the plugin checks it, signing in or enrolling", async () => {
  const { AUTH, config } = await harness();
  const { totpService } = config.resources
    .find((resource) => resource.resourceId === "admin_users")!
    .plugins!.find((candidate) => candidate.constructor.name === "TwoFactorsAuthPlugin") as unknown as {
    totpService: { verifyUserCode(...args: unknown[]): Promise<unknown>; verifySecret(...args: unknown[]): boolean };
  };
  const own = { verifyUserCode: totpService.verifyUserCode, verifySecret: totpService.verifySecret };
  let asked = 0;
  totpService.verifyUserCode = async () => ((asked += 1), { ok: true });
  totpService.verifySecret = () => ((asked += 1), true);
  try {
    const user = await account("operator");
    const fresh = await account("operator", null);
    const enrolling = (await secondStep(fresh)).jar;
    const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar: enrolling })).body.totpJWT);
    const code = (jar: Jar, body: object) => call(CONFIRM_LOGIN_PATH, { body, jar });
    for (const [what, reply] of [
      ["a wrong code", await code((await secondStep(user)).jar, { code: wrongCode(user.secret!) })],
      ["no code", await code((await secondStep(user)).jar, {})],
      ["a wrong first code", await code(enrolling, { code: wrongCode(setup.newSecret) })],
    ] as const) {
      assert.equal(reply.status, 403, what);
      assert.equal(reply.body.error, WRONG_CODE, what);
      assert.ok(!reply.cookies.has(AUTH), `${what} opened a session`);
    }
    assert.equal(asked, 0, "a code the fence refused reached the plugin's check");
    assert.equal(row(fresh.id)[TWO_FACTOR_SECRET], null);
    // The stand-in is the check the plugin asks: a code the fence spends reaches it.
    const passed = await code((await secondStep(user)).jar, { code: totp(user.secret!) });
    assert.equal(passed.body.allowedLogin, true, JSON.stringify(passed.body));
    assert.equal(asked, 1);
  } finally {
    Object.assign(totpService, own);
  }
});

test("a factor reset while a sign-in waits for its code ends that sign-in, and the next one sets up a factor", async () => {
  const { AUTH } = await harness();
  const user = await account("operator");
  const { jar } = await secondStep(user);
  // What the reset door leaves on the account.
  row(user.id)[TWO_FACTOR_SECRET] = null;
  const ended = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!) }, jar });
  assert.equal(ended.status, 403);
  assert.equal(ended.body.error, SIGN_IN_AGAIN);
  assert.ok(!ended.cookies.has(AUTH), "a sign-in begun before the reset opened a session");
  assert.equal((await secondStep(user)).redirectTo, "/setup2fa");
});

test("for any role, the secret never appears in a list, show, filter, sort or aggregate response", async () => {
  const { config } = await harness();
  const everyKey = [...catalogKeys(catalogInputFromConfig(config as never))];
  role("everything", everyKey);
  role("helpdesk", ["admin_users:list", "admin_users:show", "admin_users:filter", "admin_users:edit"]);
  const accounts = await Promise.all(
    ["security_admin", "everything", "helpdesk", "merchant", "observer", "operator", "approver"].map((name) =>
      account(name),
    ),
  );
  const secrets = rowsOf("admin_users")
    .map((candidate) => candidate[TWO_FACTOR_SECRET])
    .filter(Boolean) as string[];
  const hashes = rowsOf("admin_users").map((candidate) => candidate.password_hash as string);
  const leaks = (reply: Reply) => [...secrets, ...hashes].filter((value) => JSON.stringify(reply.body).includes(value));

  let listed = 0;
  for (const user of accounts) {
    const jar = await sessionOf(user);
    // A role that may not read accounts is refused before any guard runs.
    const mayRead = ["security_admin", "everything", "helpdesk"].includes(user.role);
    const data = (extra: object) =>
      call("/get_resource_data", {
        jar,
        body: { resourceId: "admin_users", source: "list", limit: 100, offset: 0, filters: [], sort: [], ...extra },
      });

    for (const source of ["list", "show", "edit"]) {
      const reply = await data({
        source,
        filters: source === "list" ? [] : [{ field: "id", operator: "eq", value: user.id }],
      });
      assert.deepEqual(leaks(reply), [], `${user.role} ${source}`);
      if (!reply.body.error && source === "list") listed += reply.body.data.length;
    }
    const config = await call("/get_config", { jar });
    assert.deepEqual(leaks(config), [], `${user.role} get_config`);

    const accountFields = SERVER_ONLY_FIELDS.filter((field) => field.resourceId === "admin_users");
    for (const column of accountFields.map((field) => field.column)) {
      const value = row(user.id)[column];
      for (const [what, query] of [
        ["an equality filter", { filters: [{ field: column, operator: "eq", value }] }],
        ["a prefix filter", { filters: [{ field: column, operator: "like", value: "A%" }] }],
        ["a nested filter", { filters: [{ operator: "or", subFilters: [{ field: column, operator: "eq", value }] }] }],
        ["a field comparison", { filters: [{ field: "email", operator: "eq", rightField: column }] }],
        ["a sort", { sort: [{ field: column, direction: "asc" }] }],
      ] as const) {
        for (const source of ["list", "show"]) {
          const reply = await data({ source, ...query });
          // AdminForth refuses a filter or sort on a backendOnly column; a show read must name one record by its key
          // (4.28.4), before any role is checked.
          const refusal =
            source === "show"
              ? SHOW_NAMES_ONE_RECORD
              : !mayRead
                ? "Action is not allowed"
                : `${what === "a sort" ? "Sort" : "Filter"}: column "${column}" cannot be used (backendOnly is true).`;
          assert.equal(reply.body.error, refusal, `${user.role} ${source}: ${what} on ${column}`);
        }
      }
      // The record's key passes the show read's shape, so only the column's own rule refuses the sort.
      const keyed = await data({
        source: "show",
        filters: [{ field: "id", operator: "eq", value: user.id }],
        sort: [{ field: column, direction: "asc" }],
      });
      assert.equal(
        keyed.body.error,
        mayRead ? `Sort: column "${column}" cannot be used (backendOnly is true).` : "Action is not allowed",
        `${user.role} show: a sort on ${column}`,
      );
      // Today every aggregate is refused; should that open, AdminForth's own backendOnly check must refuse these.
      const control = await call("/aggregate", {
        jar,
        body: { resourceId: "admin_users", aggregations: { n: { operation: "count" } } },
      });
      for (const [what, body] of [
        [
          "a filter",
          { aggregations: { n: { operation: "count" } }, filters: [{ field: column, operator: "eq", value }] },
        ],
        ["a group", { aggregations: { n: { operation: "count" } }, groupBy: { type: "field", field: column } }],
        ["an aggregation", { aggregations: { low: { operation: "min", field: column } } }],
      ] as const) {
        const reply = await call("/aggregate", { jar, body: { resourceId: "admin_users", ...body } });
        assert.ok(!("data" in reply.body), `${user.role} aggregated ${what} on ${column}`);
        if (control.body.error)
          assert.equal(reply.body.error, control.body.error, `${user.role}: ${what} on ${column}`);
        else
          assert.match(
            reply.body.error ?? "",
            new RegExp(`"${column}" cannot be`),
            `${user.role}: ${what} on ${column}`,
          );
      }
    }
    // The refusals above are specific: an ordinary column still filters for a role that may list.
    const ordinary = await data({ filters: [{ field: "email", operator: "eq", value: user.email }] });
    if (mayRead) assert.equal(ordinary.body.data.length, 1, user.role);
  }
  assert.ok(listed > 0, "no role listed any account, so the checks above saw nothing");

  // Nor may a generic write set it: only enrolment and the reset door write it.
  const [boss] = accounts;
  const planted = { [TWO_FACTOR_SECRET]: newSecret() };
  const edited = await call("/update_record", {
    jar: await sessionOf(boss),
    body: { resourceId: "admin_users", recordId: boss.id, record: planted },
  });
  assert.match(edited.body.error ?? "", new RegExp(`"${TWO_FACTOR_SECRET}" cannot be modified`));
  assert.equal(row(boss.id)[TWO_FACTOR_SECRET], boss.secret);
  const created = await call("/create_record", {
    jar: await sessionOf(boss),
    body: {
      resourceId: "admin_users",
      requiredColumnsToSkip: [],
      record: { email: "planted@example.com", role: "observer", password: PASSWORD, ...planted },
    },
  });
  assert.match(created.body.error ?? "", new RegExp(`"${TWO_FACTOR_SECRET}" cannot be modified`));
  assert.ok(!rowsOf("admin_users").some((candidate) => candidate.email === "planted@example.com"));
  // Nor the columns the server fills on create (AdminForth 4.28.7): an account's id and when it was made.
  for (const [column, value] of [
    ["id", randomUUID()],
    ["created_at", "2020-01-01T00:00:00Z"],
  ]) {
    const chosen = await call("/create_record", {
      jar: await sessionOf(boss),
      body: {
        resourceId: "admin_users",
        requiredColumnsToSkip: [],
        record: { email: `chosen-${column}@example.com`, role: "observer", password: PASSWORD, [column]: value },
      },
    });
    assert.match(chosen.body.error ?? "", new RegExp(`"${column}" cannot be modified`), column);
    assert.ok(!rowsOf("admin_users").some((candidate) => candidate.email === `chosen-${column}@example.com`), column);
  }
});

test("every server-only column is declared backendOnly and hidden, and the secret is one of them", async () => {
  const { config } = await harness();
  const declared: string[] = [];
  for (const resource of config.resources) {
    for (const column of resource.columns) {
      if (column.backendOnly === true) declared.push(`${resource.resourceId}.${column.name}`);
    }
  }
  const listed = SERVER_ONLY_FIELDS.map((field) => `${field.resourceId}.${field.column}`);
  assert.deepEqual(declared.sort(), [...listed].sort());
  assert.ok(listed.includes(`admin_users.${TWO_FACTOR_SECRET}`));
  const secret = config.resources
    .find((resource) => resource.resourceId === "admin_users")!
    .columns.find((column) => column.name === TWO_FACTOR_SECRET)!;
  assert.ok(
    Object.values(secret.showIn ?? {}).every((shown) => shown === false),
    JSON.stringify(secret.showIn),
  );
});

test("a show page is never sent a server-only column, even a socket that holds every key", async (t) => {
  const { admin } = await harness();
  const target = await account("operator", null);
  // An enrolled account with a stored session: the socket rule reads both before any topic.
  const watcher = await account("security_admin");
  const watching = randomUUID();
  sessions.set(`${SESSION_COLLECTION}:${watcher.id}:${watching}`, "{}");
  const received: { updates?: Row }[] = [];
  const broker = admin.websocket as unknown as { deadCheckerRunning: boolean; registerWsClient(client: unknown): void };
  broker.deadCheckerRunning = true;
  let onMessage: (message: Buffer) => Promise<void> = async () => {};
  let onClose = () => {};
  broker.registerWsClient({
    id: randomUUID(),
    adminUser: {
      pk: watcher.id,
      sessionId: watching,
      dbUser: { id: watcher.id, role: "security_admin" },
      permissions: [WILDCARD],
    },
    topics: new Set(),
    lastPing: Date.now(),
    send: (message: string) => {
      const parsed = JSON.parse(message);
      if (parsed.type === "message") received.push(parsed.data);
    },
    close: () => {},
    onMessage: (handler: (message: Buffer) => Promise<void>) => {
      onMessage = handler;
    },
    onClose: (handler: () => void) => {
      onClose = handler;
    },
  });
  // Gone with the test: a later test's re-authorization would reach this socket, which has nothing to re-authorize with.
  t.after(() => onClose());
  await onMessage(Buffer.from(JSON.stringify({ type: "subscribe", topic: `/showPage/admin_users/${target.id}` })));

  const { jar } = await secondStep(target);
  const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  assert.equal(
    (await call(CONFIRM_LOGIN_PATH, { body: { code: totp(setup.newSecret) }, jar })).body.allowedLogin,
    true,
  );
  assert.equal(row(target.id)[TWO_FACTOR_SECRET], setup.newSecret);
  // A new password goes through the connector, which publishes its values to the show page.
  const saved = await call("/update_record", {
    jar: await sessionOf(watcher),
    body: { resourceId: "admin_users", recordId: target.id, record: { password: "Changed-24680-Pass" } },
  });
  assert.equal(saved.body.ok, true, JSON.stringify(saved.body));
  assert.ok(received.length > 0, "the show page got no update at all, so nothing was checked");
  for (const message of received) {
    for (const kept of [setup.newSecret, String(row(target.id).password_hash)]) {
      assert.ok(!JSON.stringify(message).includes(kept), "a server-only value reached a show page");
    }
    assert.deepEqual(
      Object.keys(message.updates ?? {}).filter((column) =>
        SERVER_ONLY_FIELDS.some((field) => field.column === column),
      ),
      [],
    );
  }
});

test("the observer's list or dropdown read past a bound is refused at once, naming the bound", async () => {
  const observer = await account("observer");
  const jar = await sessionOf(observer);
  const read = (path: string, body: object) => call(path, { jar, body: { offset: 0, filters: [], sort: [], ...body } });
  const list = { resourceId: "wallet_transactions", source: "list" };
  // A filter the observer may use, so only a bound can refuse it.
  assert.ok(
    Array.isArray((await read("/get_resource_data", { ...list, limit: 10 })).body.data),
    "premise: the observer lists",
  );
  const asked = Date.now();
  const wide = await read("/get_resource_data", {
    ...list,
    limit: 10,
    filters: [{ field: "id", operator: "in", value: Array.from({ length: 25_000 }, (_, at) => `t${at}`) }],
  });
  assert.match(wide.body.error ?? "", new RegExp(`at most ${READ_BOUNDS.values} values`));
  const long = await read("/get_resource_data", { ...list, limit: 1_000_000 });
  assert.match(long.body.error ?? "", new RegExp(`at most ${READ_BOUNDS.rows} rows`));
  const dropdown = await read("/get_resource_foreign_data", {
    resourceId: "wallet_transactions",
    column: "blockchain_id",
    limit: 1_000_000,
  });
  assert.match(dropdown.body.error ?? "", new RegExp(`at most ${READ_BOUNDS.rows} rows`));
  assert.ok(Date.now() - asked < 2000, `three refusals took ${Date.now() - asked} ms`);
});

// AdminForth 4.27.4 kept topics in a plain object: an unsubscribe from Object.prototype's names threw, and the process exited.
test("a socket with no session that unsubscribes from toString, __proto__ or constructor leaves the broker serving", async (t) => {
  const { admin } = await harness();
  const broker = admin.websocket as unknown as { deadCheckerRunning: boolean; registerWsClient(client: unknown): void };
  broker.deadCheckerRunning = true;
  const sent: string[] = [];
  let onMessage: (message: Buffer) => Promise<void> = async () => {};
  let onClose = () => {};
  broker.registerWsClient({
    id: randomUUID(),
    adminUser: null,
    topics: new Set(),
    lastPing: Date.now(),
    send: (message: string) => sent.push(message),
    close: () => {},
    onMessage: (handler: (message: Buffer) => Promise<void>) => {
      onMessage = handler;
    },
    onClose: (handler: () => void) => {
      onClose = handler;
    },
  });
  t.after(() => onClose());
  for (const topic of ["toString", "__proto__", "constructor", "hasOwnProperty"]) {
    await onMessage(Buffer.from(JSON.stringify({ type: "unsubscribe", topic })));
  }
  await onMessage(Buffer.from("ping"));
  assert.equal(sent.at(-1), "pong");
});

test("a reset needs its key, writes the audit row first, and makes the account set up again", async () => {
  const { config } = await harness();
  const action = (
    config.resources.find((resource) => resource.resourceId === "admin_users")!.options as unknown as {
      actions: { id: string; name: string }[];
    }
  ).actions.find((candidate) => candidate.name === "Reset two-factor")!;
  // AdminForth runs a custom action only on a record its user can list.
  role("resetter", ["admin_users:list", "admin_users:show", TWO_FACTOR_RESET]);
  role("unlisted_resetter", ["admin_users:show", TWO_FACTOR_RESET]);
  role("helpdesk_only", ["admin_users:list", "admin_users:show", "admin_users:edit"]);
  const reset = async (actor: { id: string; email: string }, target: { id: string }) =>
    call("/start_custom_action", {
      jar: await sessionOf(actor),
      body: { resourceId: "admin_users", actionId: action.id, recordId: target.id },
    });
  const auditedFor = (id: string) => rowsOf("audit_events").filter((event) => event.target_id === id);

  const target = await account("operator");
  const unchanged = (why: string, whom = target) => {
    assert.equal(row(whom.id)[TWO_FACTOR_SECRET], whom.secret, why);
    assert.equal(auditedFor(whom.id).length, 0, why);
  };

  // Same role, so only the missing key can refuse it.
  const helpdesk = await account("helpdesk_only");
  const colleague = await account("helpdesk_only");
  assert.match((await reset(helpdesk, colleague)).body.error ?? "", /not allowed/);
  unchanged("reset without the key", colleague);

  // A peer it does not outrank, so only the missing list grant can refuse it.
  const unlisted = await account("unlisted_resetter");
  const unlistedPeer = await account("unlisted_resetter");
  assert.match((await reset(unlisted, unlistedPeer)).body.error ?? "", /not allowed/);
  unchanged("reset of an account its actor cannot list", unlistedPeer);

  const resetter = await account("resetter");
  const refused = await reset(resetter, target);
  assert.match(refused.body.error ?? "", /your own role does not hold/);
  unchanged("reset of an account that outranks the actor");

  const boss = await account("security_admin");
  refusingWrites.add("audit_events");
  try {
    assert.ok((await reset(boss, target)).body.error);
  } finally {
    refusingWrites.delete("audit_events");
  }
  unchanged("reset whose audit row could not be written");

  const own = await reset(boss, boss);
  assert.match(own.body.error ?? "", /your own two-factor/);
  assert.equal(row(boss.id)[TWO_FACTOR_SECRET], boss.secret);
  assert.equal(auditedFor(boss.id).length, 0, "a refused self-reset was audited as done");

  const open = await sessionOf(target);
  assert.equal((await call("/check_auth", { jar: open })).status, 200);
  writes.length = 0;
  const done = await reset(boss, target);
  assert.equal(done.body.ok, true, JSON.stringify(done.body));
  assert.deepEqual(writes, [
    "create audit_events",
    `revoke sessions ${SESSION_COLLECTION}:${target.id}:`,
    `update admin_users ${target.id} ${TWO_FACTOR_SECRET}`,
    `revoke sessions ${SESSION_COLLECTION}:${target.id}:`,
  ]);
  const [event] = auditedFor(target.id);
  assert.equal(event.action, "admin_console.admin_users.twofa_reset");
  assert.equal(event.actor_id, boss.email);
  assert.ok(!JSON.stringify(event).includes(target.secret!), "the audit row carries the secret");
  assert.equal(row(target.id)[TWO_FACTOR_SECRET], null);
  assert.equal((await call("/check_auth", { jar: open })).status, 401, "the reset left the account signed in");
  assert.equal((await secondStep(target)).redirectTo, "/setup2fa");

  // A holder may reset an account it does not outrank.
  const peer = await account("resetter");
  assert.equal((await reset(resetter, peer)).body.ok, true);

  const input = catalogInputFromConfig(config as never);
  assert.ok(catalogKeys(input).has(TWO_FACTOR_RESET));
  assert.equal(DOORS.find((door) => doorKey(door.door) === TWO_FACTOR_RESET)?.risk, "high");
  for (const seeded of seedRoleGrants(input)) assert.ok(!seeded.permissions.includes(TWO_FACTOR_RESET), seeded.name);
  // The plugin's sign-in steps are routes, not grantable pages.
  assert.deepEqual(
    [...catalogKeys(input)].filter((key) => /2fa/.test(key)),
    [],
  );
});

const resetAction = async () => {
  const { config } = await harness();
  return (
    config.resources.find((resource) => resource.resourceId === "admin_users")!.options as unknown as {
      actions: { id: string; name: string }[];
    }
  ).actions.find((candidate) => candidate.name === "Reset two-factor")!;
};

test("a reset signs the account out for good: after it enrols again, a session from before is refused over HTTP and on the socket", async () => {
  const { admin, AUTH } = await harness();
  const action = await resetAction();
  const boss = await account("security_admin");
  const target = await account("operator");
  const before = await sessionOf(target);
  const other = await account("operator");
  const bystander = await sessionOf(other);
  const subscribe = admin.config.auth!.websocketTopicAuth!;
  // What the websocket holds: the token verified when it connected, before the reset.
  const socket = await admin.auth.verify(before.get(AUTH)!, "auth");
  assert.equal((await call("/check_auth", { jar: before })).status, 200);
  assert.equal(await subscribe("/live/payouts", socket as never), true);
  assert.equal(await subscribe(`/showPage/withdrawals/${randomUUID()}`, socket as never), true);

  const bossJar = await sessionOf(boss);
  const reset = () =>
    call("/start_custom_action", {
      jar: bossJar,
      body: { resourceId: "admin_users", actionId: action.id, recordId: target.id },
    });

  // A reset whose sessions cannot be ended says so, clears nothing, and can be run again.
  refusingSql.add(SESSION_SQL.revokeAll);
  try {
    assert.match((await reset()).body.error ?? "", /was not reset: its open sessions were not ended/);
  } finally {
    refusingSql.delete(SESSION_SQL.revokeAll);
  }
  assert.equal(row(target.id)[TWO_FACTOR_SECRET], target.secret, "a factor was cleared while its sessions stayed open");
  assert.equal((await reset()).body.ok, true);
  assert.equal(await subscribe("/live/payouts", socket as never), false, "its open socket subscribes after the reset");

  // The owner sets up a new authenticator: the factor is on record again.
  const { redirectTo, jar } = await secondStep(target);
  assert.equal(redirectTo, "/setup2fa");
  const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  const enrolled = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(setup.newSecret) }, jar });
  assert.equal(enrolled.body.allowedLogin, true);
  assert.equal(row(target.id)[TWO_FACTOR_SECRET], setup.newSecret);

  assert.equal(
    (await call("/check_auth", { jar: before })).status,
    401,
    "a session from before the reset came back with the new factor",
  );
  assert.equal(await subscribe("/live/payouts", socket as never), false, "its open socket still subscribes");
  assert.equal(await subscribe(`/showPage/withdrawals/${randomUUID()}`, socket as never), false);
  // Only the reset account: its new session and another account's stay open.
  assert.equal((await call("/check_auth", { jar: new Map([[AUTH, enrolled.cookies.get(AUTH)!]]) })).status, 200);
  assert.equal((await call("/check_auth", { jar: bystander })).status, 200);
});

test("a new password ends every session the old one opened, the account's socket included, but keeps the editor's own", async () => {
  const { admin, AUTH } = await harness();
  const boss = await account("security_admin");
  const member = await account("operator");
  const bossJar = await sessionOf(boss);
  const bossElsewhere = await sessionOf(boss);
  const memberJar = await sessionOf(member);
  const bystander = await sessionOf(await account("operator"));
  const socket = await admin.auth.verify(memberJar.get(AUTH)!, "auth");
  const subscribe = admin.config.auth!.websocketTopicAuth!;
  const save = (jar: Jar, recordId: string, record: Row) =>
    call("/update_record", { jar, body: { resourceId: "admin_users", recordId, record } });

  // An edit that sets no password ends nothing.
  assert.equal((await save(bossJar, member.id, { email: `renamed-${member.email}` })).body.ok, true);
  assert.equal((await call("/check_auth", { jar: memberJar })).status, 200);
  assert.equal(await subscribe("/live/payouts", socket as never), true);

  const changed = await save(bossJar, member.id, { password: "Changed-98765-Pass" });
  assert.equal(changed.body.ok, true, JSON.stringify(changed.body));
  assert.equal(
    (await call("/check_auth", { jar: memberJar })).status,
    401,
    "a session the old password opened still works",
  );
  assert.equal(await subscribe("/live/payouts", socket as never), false, "its open socket still subscribes");
  assert.equal((await call("/check_auth", { jar: bystander })).status, 200, "another account was signed out");

  // Your own new password signs you out everywhere else, not here.
  assert.equal((await save(bossJar, boss.id, { password: "Changed-12345-Pass" })).body.ok, true);
  assert.equal((await call("/check_auth", { jar: bossJar })).status, 200, "changing your own password signed you out");
  assert.equal(
    (await call("/check_auth", { jar: bossElsewhere })).status,
    401,
    "your other session survived your new password",
  );

  // A revoke that fails says so, and saving the password again ends them.
  const again = await sessionOf(member);
  refusingSql.add(SESSION_SQL.revokeAll);
  try {
    assert.match(
      (await save(bossJar, member.id, { password: "Changed-55555-Pass" })).body.error ?? "",
      /its open sessions were not ended\. Save the new password again\./,
    );
  } finally {
    refusingSql.delete(SESSION_SQL.revokeAll);
  }
  assert.equal((await call("/check_auth", { jar: again })).status, 200);
  assert.equal((await save(bossJar, member.id, { password: "Changed-55555-Pass" })).body.ok, true);
  assert.equal((await call("/check_auth", { jar: again })).status, 401);
});

test("a socket that follows a topic stops hearing it once its account moves to a role without the topic's key", async (t) => {
  const { admin } = await harness();
  role("audit_and_payouts", ["audit_events:list", "withdrawals:list"]);
  role("payouts_only", ["withdrawals:list"]);
  const member = await account("audit_and_payouts");
  const cookies = [...(await sessionOf(member))].map(([key, value]) => ({ key, value }));
  // As AdminForth's express server builds a socket: authorized at the handshake, again on the broker's 10 s beat.
  const extra = {
    body: {},
    query: {},
    headers: {},
    cookies,
    requestUrl: "/admin/afws",
    meta: {},
    websocket: "reauthorize",
  };
  const authorize = () => admin.auth.authorizeByCookies({ cookies, response: {}, extra } as never);
  const handshake = await authorize();
  assert.equal(handshake.status, "ok");
  const broker = admin.websocket as unknown as {
    deadCheckerRunning: boolean;
    registerWsClient(client: unknown): void;
    reauthorizeClients(): Promise<void>;
  };
  broker.deadCheckerRunning = true;
  const heard: string[] = [];
  let onMessage: (message: Buffer) => Promise<void> = async () => {};
  let onClose = () => {};
  broker.registerWsClient({
    id: randomUUID(),
    adminUser: handshake.adminUser,
    authorize,
    topics: new Set(),
    lastPing: Date.now(),
    send: (message: string) => {
      const parsed = JSON.parse(message);
      if (parsed.type === "message") heard.push(parsed.topic);
    },
    close: () => {},
    onMessage: (handler: (message: Buffer) => Promise<void>) => {
      onMessage = handler;
    },
    onClose: (handler: () => void) => {
      onClose = handler;
    },
  });
  t.after(() => onClose());
  for (const topic of ["/live/audit", "/live/payouts"])
    await onMessage(Buffer.from(JSON.stringify({ type: "subscribe", topic })));

  // The relay over the console's real broker; its listener only ever hears what this test notifies.
  let notify: (message: { payload?: string }) => void = () => {};
  const listener = {
    query: async () => ({}),
    on: (event: string, handler: (message: { payload?: string }) => void) => {
      if (event === "notification") notify = handler;
    },
    release: () => {},
  };
  initLiveUpdates(
    {
      resource: () => ({ dataConnector: { client: { connect: async () => listener } } }),
      websocket: admin.websocket,
    } as never,
    { info: () => {}, error: () => {} },
  );
  await new Promise((resolve) => setImmediate(resolve));
  assert.deepEqual(heard.sort(), ["/live/audit", "/live/payouts"], "the socket heard nothing, so nothing was checked");

  row(member.id).role = "payouts_only";
  await broker.reauthorizeClients();
  heard.length = 0;
  t.mock.timers.enable({ apis: ["setTimeout"] });
  notify({ payload: JSON.stringify({ t: "audit_events" }) });
  notify({ payload: JSON.stringify({ t: "withdrawals" }) });
  t.mock.timers.tick(Math.max(TOPIC_DEBOUNCE_MS.audit, TOPIC_DEBOUNCE_MS.payouts));
  await new Promise((resolve) => setImmediate(resolve));
  t.mock.timers.reset();
  assert.ok(heard.includes("/live/payouts"), "the socket stopped hearing a topic its new role still holds");
  assert.ok(!heard.includes("/live/audit"), "a demoted account's socket still hears the audit log it joined before");
});

// Sets up a new authenticator for an account whose factor was reset.
async function enrolAgain(user: { email: string }) {
  const { jar } = await secondStep(user);
  const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  assert.equal(
    (await call(CONFIRM_LOGIN_PATH, { body: { code: totp(setup.newSecret) }, jar })).body.allowedLogin,
    true,
  );
}

test("any spelling of an account's id resets that account under its stored id: its sessions stay ended after it enrols again", async () => {
  const action = await resetAction();
  const bossJar = await sessionOf(await account("security_admin"));
  for (const spell of SPELLINGS) {
    const target = await account("operator");
    const before = await sessionOf(target);
    const recordId = spell(target.id);
    writes.length = 0;
    const done = await call("/start_custom_action", {
      jar: bossJar,
      body: { resourceId: "admin_users", actionId: action.id, recordId },
    });
    assert.equal(done.body.ok, true, `${recordId}: ${JSON.stringify(done.body)}`);
    assert.deepEqual(
      writes,
      [
        "create audit_events",
        `revoke sessions ${SESSION_COLLECTION}:${target.id}:`,
        `update admin_users ${target.id} ${TWO_FACTOR_SECRET}`,
        `revoke sessions ${SESSION_COLLECTION}:${target.id}:`,
      ],
      recordId,
    );
    const audited = rowsOf("audit_events").filter(
      (event) => event.action === "admin_console.admin_users.twofa_reset" && event.target_id === target.id,
    );
    assert.equal(audited.length, 1, `${recordId}: the audit row names another spelling`);

    await enrolAgain(target);
    assert.equal(
      (await call("/check_auth", { jar: before })).status,
      401,
      `${recordId}: a session from before the reset came back`,
    );
  }
});

test("no spelling of your own id resets your own two-factor sign-in", async () => {
  const action = await resetAction();
  const boss = await account("security_admin");
  const bossJar = await sessionOf(boss);
  const audits = rowsOf("audit_events").length;
  for (const recordId of SPELLINGS.map((spell) => spell(boss.id))) {
    const own = await call("/start_custom_action", {
      jar: bossJar,
      body: { resourceId: "admin_users", actionId: action.id, recordId },
    });
    assert.match(own.body.error ?? "", /your own two-factor/, recordId);
  }
  assert.equal(row(boss.id)[TWO_FACTOR_SECRET], boss.secret);
  assert.equal(rowsOf("audit_events").length, audits, "a refused self-reset was audited");
  assert.equal((await call("/check_auth", { jar: bossJar })).status, 200, "a refused self-reset ended the session");
});

test("a token with no session id opens nothing, over HTTP or on the socket, before a reset or after the account enrols again", async () => {
  const { admin, AUTH } = await harness();
  const action = await resetAction();
  const target = await account("operator");
  const subscribe = admin.config.auth!.websocketTopicAuth!;
  // From before the sessions plugin, or minted with the secret.
  const sessionless = admin.auth.issueJWT({ username: target.email, pk: target.id }, "auth", "1h");
  const socket = await admin.auth.verify(sessionless, "auth");
  const refused = async (when: string) => {
    assert.equal(
      (await call("/check_auth", { jar: new Map([[AUTH, sessionless]]) })).status,
      401,
      `${when}: over HTTP`,
    );
    assert.equal(await subscribe("/live/payouts", socket as never), false, `${when}: a live topic`);
    assert.equal(
      await subscribe(`/showPage/withdrawals/${randomUUID()}`, socket as never),
      false,
      `${when}: a show page`,
    );
  };
  // The same account with a session is let in, so the refusals are about the session id.
  assert.equal((await call("/check_auth", { jar: await sessionOf(target) })).status, 200);
  await refused("enrolled");

  const bossJar = await sessionOf(await account("security_admin"));
  const done = await call("/start_custom_action", {
    jar: bossJar,
    body: { resourceId: "admin_users", actionId: action.id, recordId: target.id },
  });
  assert.equal(done.body.ok, true);
  await enrolAgain(target);
  await refused("after a reset and a new enrolment");
});

test("a code signs in once: the same code, or an earlier step's, is refused until the next step", async (t) => {
  const { AUTH } = await harness();
  // Mid-step, and still until ticked, so no step boundary moves under the test.
  const start = (Math.floor(Date.now() / 30_000) + 1) * 30_000 + 12_000;
  t.mock.timers.enable({ apis: ["Date"], now: start });
  const user = await account("operator");
  const signIn = async (at: number) =>
    call(CONFIRM_LOGIN_PATH, { body: { code: totp(user.secret!, at) }, jar: (await secondStep(user)).jar });

  const first = await signIn(start);
  assert.equal(first.body.allowedLogin, true, JSON.stringify(first.body));
  for (const [what, at] of [
    ["the same code", start],
    ["the previous step's code", start - 30_000],
  ] as const) {
    const replayed = await signIn(at);
    assert.equal(replayed.status, 403, what);
    assert.equal(replayed.body.error, REPLAYED_CODE, what);
    assert.ok(!replayed.cookies.has(AUTH), `${what} opened a session`);
  }
  // The window reaches one step ahead; that code is new, and spends its step too.
  assert.equal((await signIn(start + 30_000)).body.allowedLogin, true);
  t.mock.timers.tick(30_000);
  assert.equal((await signIn(start + 30_000)).body.error, REPLAYED_CODE, "the next step's code, used early, came back");
  t.mock.timers.tick(30_000);
  assert.equal((await signIn(start + 60_000)).body.allowedLogin, true);

  // Enrolling spends its code as well: it cannot sign in a second time.
  const fresh = await account("operator", null);
  const { jar } = await secondStep(fresh);
  const setup = payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  const code = totp(setup.newSecret, start + 60_000);
  assert.equal((await call(CONFIRM_LOGIN_PATH, { body: { code }, jar })).body.allowedLogin, true);
  const again = await call(CONFIRM_LOGIN_PATH, { body: { code }, jar: (await secondStep(fresh)).jar });
  assert.equal(again.body.error, REPLAYED_CODE);
});

// An enrolment begun while the account had no factor replaced the one its owner set up.
test("an enrolment begun before the owner enrolled is refused, and a new password ends a sign-in at its second step", async (t) => {
  const { AUTH } = await harness();
  const start = (Math.floor(Date.now() / 30_000) + 1) * 30_000 + 12_000;
  t.mock.timers.enable({ apis: ["Date"], now: start });
  const setupOf = async (jar: Jar) => payloadOf((await call("/plugin/twofa/initSetup", { jar })).body.totpJWT);
  const enrolments = (id: string) =>
    rowsOf("audit_events").filter(
      (event) => event.action === "admin_console.admin_users.twofa_enrolled" && event.target_id === id,
    );
  const refused = (reply: Reply, error: string, what: string) => {
    assert.equal(reply.status, 403, what);
    assert.equal(reply.body.error, error, what);
    assert.ok(!reply.cookies.has(AUTH), `${what} opened a session`);
  };

  // Someone who knows the password starts an enrolment and waits; the owner enrols meanwhile.
  const peer = await account("operator", null);
  const thief = (await secondStep(peer)).jar;
  const stolen = await setupOf(thief);
  const owner = (await secondStep(peer)).jar;
  const own = await setupOf(owner);
  writes.length = 0;
  const enrolled = await call(CONFIRM_LOGIN_PATH, { body: { code: totp(own.newSecret, start) }, jar: owner });
  assert.equal(enrolled.body.allowedLogin, true, JSON.stringify(enrolled.body));
  assert.deepEqual(
    writes.filter((write) => write.includes("admin_users")),
    [`enrol admin_users ${peer.id}`],
  );
  assert.equal(row(peer.id)[TWO_FACTOR_SECRET], own.newSecret);
  assert.deepEqual(
    enrolments(peer.id).map((event) => [event.actor_type, event.actor_id, event.metadata]),
    [["admin_user", peer.email, { actor_role: "operator", actor_account_id: peer.id }]],
  );
  assert.ok(!JSON.stringify(enrolments(peer.id)).includes(own.newSecret), "the audit row carries the secret");

  // A later step, so only the factor on record can refuse the waiting enrolment.
  t.mock.timers.tick(30_000);
  refused(
    await call(CONFIRM_LOGIN_PATH, { body: { code: totp(stolen.newSecret, start + 30_000) }, jar: thief }),
    FACTOR_ON_RECORD,
    "the enrolment begun first",
  );
  assert.equal(row(peer.id)[TWO_FACTOR_SECRET], own.newSecret, "the waiting enrolment replaced the owner's factor");
  assert.equal(enrolments(peer.id).length, 1, "a refused enrolment was audited");

  // A new password, as the runbook advises, ends an enrolment or a code step begun under the old one.
  const fresh = await account("operator", null);
  const waiting = (await secondStep(fresh)).jar;
  const late = await setupOf(waiting);
  const holder = await account("operator");
  const coding = (await secondStep(holder)).jar;
  for (const changed of [fresh, holder]) {
    row(changed.id).password_hash = await AdminForth.Utils.generatePasswordHash("Another-Horse-8-Battery");
  }
  refused(
    await call(CONFIRM_LOGIN_PATH, { body: { code: totp(late.newSecret, start + 30_000) }, jar: waiting }),
    SIGN_IN_AGAIN,
    "an enrolment begun under the old password",
  );
  assert.equal(row(fresh.id)[TWO_FACTOR_SECRET], null);
  assert.equal(enrolments(fresh.id).length, 0);
  refused(
    await call(CONFIRM_LOGIN_PATH, { body: { code: totp(holder.secret!, start + 30_000) }, jar: coding }),
    SIGN_IN_AGAIN,
    "a code step begun under the old password",
  );
});

async function firstAccount() {
  const first = await account("security_admin", null);
  row(first.id)[PASSWORD_CHANGE_REQUIRED] = true;
  return first;
}

test("the first password opens no session and starts no second step: it only leads to setting the account's own", async () => {
  const { AUTH, PENDING, FIRST } = await harness();
  const first = await firstAccount();
  const signIn = await call("/login", { body: { username: first.email, password: PASSWORD, rememberMe: false } });
  assert.equal(signIn.status, 200, JSON.stringify(signIn.body));
  assert.deepEqual([signIn.body.redirectTo, signIn.body.allowedLogin], [SET_PASSWORD_PAGE, false]);
  assert.ok(!signIn.cookies.has(AUTH), "the first password opened a session");
  assert.ok(!signIn.cookies.has(PENDING), "the first password started the authenticator step");
  const jar: Jar = new Map([[FIRST, signIn.cookies.get(FIRST)!]]);
  assert.ok(jar.get(FIRST), "the sign-in carried nothing to the password page");

  // Without the sign-in, or with a password the Users page would refuse, or the first one again, nothing changes.
  const refusal = async (body: unknown, cookies: Jar) => {
    const reply = await call(FIRST_PASSWORD_PATH, { body, jar: cookies });
    return [reply.status, reply.body?.error];
  };
  assert.deepEqual(await refusal({ password: OWN_PASSWORD }, new Map()), [403, SIGN_IN_ENDED]);
  assert.deepEqual(await refusal({ password: "Short-Pass1" }, jar), [
    400,
    `Use at least ${PASSWORD_MIN_LENGTH} characters.`,
  ]);
  assert.deepEqual(await refusal({ password: "no-capital-letter-1" }, jar), [400, PASSWORD_PATTERN.message]);
  assert.deepEqual(await refusal({ password: PASSWORD }, jar), [400, SAME_PASSWORD]);
  assert.deepEqual(await refusal({}, jar), [400, `Use at least ${PASSWORD_MIN_LENGTH} characters.`]);
  assert.equal(row(first.id)[PASSWORD_CHANGE_REQUIRED], true);
  assert.ok(await AdminForth.Utils.verifyPassword(PASSWORD, String(row(first.id).password_hash)));

  const set = await call(FIRST_PASSWORD_PATH, { body: { password: OWN_PASSWORD }, jar });
  assert.deepEqual([set.status, set.body], [200, { ok: true }]);
  assert.equal(row(first.id)[PASSWORD_CHANGE_REQUIRED], false);
  assert.ok(await AdminForth.Utils.verifyPassword(OWN_PASSWORD, String(row(first.id).password_hash)));
  assert.deepEqual(
    rowsOf("audit_events")
      .filter((event) => event.target_id === first.id)
      .map((event) => [event.action, event.actor_type, event.actor_id, event.metadata]),
    [
      [
        "admin_console.admin_users.first_password_set",
        "admin_user",
        first.email,
        { actor_role: "security_admin", actor_account_id: first.id },
      ],
    ],
  );
  assert.ok(!JSON.stringify(rowsOf("audit_events")).includes(OWN_PASSWORD), "the audit row carries the password");
  // The same sign-in sets no second password.
  assert.deepEqual(await refusal({ password: "Third-Horse-7-Staple" }, jar), [403, SIGN_IN_ENDED]);
  assert.ok(await AdminForth.Utils.verifyPassword(OWN_PASSWORD, String(row(first.id).password_hash)));
});

test("a password set by anyone since the first sign-in ends it, and an account without the flag is never sent there", async () => {
  const { PENDING, FIRST } = await harness();
  const first = await firstAccount();
  const signIn = await call("/login", { body: { username: first.email, password: PASSWORD, rememberMe: false } });
  const jar: Jar = new Map([[FIRST, signIn.cookies.get(FIRST)!]]);
  row(first.id).password_hash = await AdminForth.Utils.generatePasswordHash("Admin-Set-4-Horse");
  assert.deepEqual(
    [(await call(FIRST_PASSWORD_PATH, { body: { password: OWN_PASSWORD }, jar })).body?.error],
    [SIGN_IN_ENDED],
  );
  assert.equal(row(first.id)[PASSWORD_CHANGE_REQUIRED], true);

  const other = await account("operator", null);
  const plain = await call("/login", { body: { username: other.email, password: PASSWORD, rememberMe: false } });
  assert.equal(plain.body.redirectTo, "/setup2fa");
  assert.ok(plain.cookies.get(PENDING) && !plain.cookies.has(FIRST));
});

// The printed password signs in for its day only; past it, neither a new sign-in nor a set-password page
// opened before it takes it, and the account keeps its flag for the next start to print a new one.
test("a printed first password that expired unused signs in no more, and a set begun before its end is refused", async () => {
  const { AUTH, PENDING, FIRST } = await harness();
  const first = await firstAccount();
  row(first.id)[FIRST_PASSWORD_EXPIRES] = new Date(Date.now() + 60_000).toISOString();
  const signIn = await call("/login", { body: { username: first.email, password: PASSWORD, rememberMe: false } });
  assert.equal(signIn.body.redirectTo, SET_PASSWORD_PAGE, "a printed password inside its day");
  const jar: Jar = new Map([[FIRST, signIn.cookies.get(FIRST)!]]);

  row(first.id)[FIRST_PASSWORD_EXPIRES] = new Date(Date.now() - 1000).toISOString();
  const set = await call(FIRST_PASSWORD_PATH, { body: { password: OWN_PASSWORD }, jar });
  assert.deepEqual([set.status, set.body], [403, { error: FIRST_PASSWORD_EXPIRED }]);
  assert.equal(row(first.id)[PASSWORD_CHANGE_REQUIRED], true);
  assert.ok(await AdminForth.Utils.verifyPassword(PASSWORD, String(row(first.id).password_hash)));
  const again = await call("/login", { body: { username: first.email, password: PASSWORD, rememberMe: false } });
  assert.deepEqual(
    [again.body.error, again.body.allowedLogin, again.body.redirectTo],
    [FIRST_PASSWORD_EXPIRED, false, undefined],
  );
  assert.ok(
    !again.cookies.has(AUTH) && !again.cookies.has(PENDING) && !again.cookies.has(FIRST),
    "an expired password opened a step",
  );
  // Only a printed one ends: the same account with no deadline is still sent to set its own.
  row(first.id)[FIRST_PASSWORD_EXPIRES] = null;
  assert.equal(
    (await call("/login", { body: { username: first.email, password: PASSWORD, rememberMe: false } })).body.redirectTo,
    SET_PASSWORD_PAGE,
  );
});

// CREATED-ACCOUNTS: the administrator knows the password they typed, so the account sets its own at its first sign-in,
// as the first account does, then sets up a factor; a password set under Users ends a printed one's deadline.
test("an account made under Users sets its own password at its first sign-in, and a password set there has no deadline", async () => {
  const { AUTH, PENDING, FIRST } = await harness();
  const jar = await sessionOf(await account("security_admin"));
  const email = `made-${randomUUID().slice(0, 8)}@example.com`;
  const made = await call("/create_record", {
    jar,
    body: {
      resourceId: "admin_users",
      requiredColumnsToSkip: [],
      record: { email, role: "observer", password: PASSWORD },
    },
  });
  assert.equal(made.body.ok, true, JSON.stringify(made.body));
  const created = rowsOf("admin_users").find((candidate) => candidate.email === email)!;
  assert.deepEqual([created[PASSWORD_CHANGE_REQUIRED], created[FIRST_PASSWORD_EXPIRES] ?? null], [true, null]);
  const signIn = await call("/login", { body: { username: email, password: PASSWORD, rememberMe: false } });
  assert.deepEqual(
    [signIn.body.redirectTo, signIn.cookies.has(PENDING), signIn.cookies.has(AUTH)],
    [SET_PASSWORD_PAGE, false, false],
  );
  const own = await call(FIRST_PASSWORD_PATH, {
    body: { password: OWN_PASSWORD },
    jar: new Map([[FIRST, signIn.cookies.get(FIRST)!]]),
  });
  assert.deepEqual([own.status, own.body], [200, { ok: true }]);
  assert.equal(
    (await call("/login", { body: { username: email, password: OWN_PASSWORD, rememberMe: false } })).body.redirectTo,
    "/setup2fa",
  );

  const printed = await firstAccount();
  row(printed.id)[FIRST_PASSWORD_EXPIRES] = new Date(Date.now() - 1000).toISOString();
  const reset = await call("/update_record", {
    jar,
    body: { resourceId: "admin_users", recordId: printed.id, record: { password: "Admin-Set-4-Horse" } },
  });
  assert.equal(reset.body.ok, true, JSON.stringify(reset.body));
  assert.deepEqual([row(printed.id)[FIRST_PASSWORD_EXPIRES], row(printed.id)[PASSWORD_CHANGE_REQUIRED]], [null, true]);
  assert.equal(
    (await call("/login", { body: { username: printed.email, password: "Admin-Set-4-Horse", rememberMe: false } })).body
      .redirectTo,
    SET_PASSWORD_PAGE,
  );
});

// An account named Owner@ beside owner@ would read as the owner in the audit log.
test("an e-mail is kept in lower case on every write, so no two accounts differ by case, and a sign-in ignores case", async () => {
  const { admin } = await harness();
  const jar = await sessionOf(await account("security_admin"));
  const local = `case-${randomUUID().slice(0, 8)}`;
  const email = `${local}@example.com`;
  const create = (typed: string) =>
    call("/create_record", {
      jar,
      body: {
        resourceId: "admin_users",
        requiredColumnsToSkip: [],
        record: { email: typed, role: "observer", password: PASSWORD },
      },
    });
  const made = await create(` ${local.toUpperCase()}@Example.COM `);
  assert.equal(made.body.ok, true, JSON.stringify(made.body));
  const named = () => rowsOf("admin_users").filter((candidate) => String(candidate.email).toLowerCase() === email);
  assert.deepEqual(
    named().map((candidate) => candidate.email),
    [email],
  );
  const [created] = named();
  assert.deepEqual(
    rowsOf("audit_events")
      .filter((event) => event.action === "admin_console.admin_users.create" && event.target_id === created.id)
      .map((event) => (event.after_state as Row).email),
    [email],
  );
  assert.notEqual((await create(`${local}@EXAMPLE.com`)).body.ok, true, "a case twin was created");
  const other = await account("observer");
  const twin = await call("/update_record", {
    jar,
    body: { resourceId: "admin_users", recordId: other.id, record: { email: email.toUpperCase() } },
  });
  assert.notEqual(twin.body.ok, true, "an account was renamed into a case twin");
  assert.equal(named().length, 1);
  const renamed = await call("/update_record", {
    jar,
    body: { resourceId: "admin_users", recordId: other.id, record: { email: `Renamed-${local}@Example.com` } },
  });
  assert.equal(renamed.body.ok, true, JSON.stringify(renamed.body));
  assert.equal(row(other.id).email, `renamed-${local}@example.com`);

  // The first account is made through the data API, not a form.
  const first = randomUUID();
  await admin
    .resource("admin_users")
    .create({ id: first, email: ` First-${local}@Example.com`, role: "security_admin" } as never);
  assert.equal(row(first).email, `first-${local}@example.com`);

  for (const typed of [email, email.toUpperCase(), ` ${local}@Example.Com `]) {
    const signIn = await call("/login", { body: { username: typed, password: PASSWORD, rememberMe: false } });
    assert.equal(signIn.status, 200, `${typed}: ${JSON.stringify(signIn.body)}`);
    assert.equal(signIn.body.redirectTo, SET_PASSWORD_PAGE, typed);
  }
});

// AdminForth checks list on a dropdown's source alone and reads its target past the target's list hooks.
test("a foreign-key dropdown lists its target only to a role that may list it, and as the target's list fences it", async () => {
  const { config } = await harness();
  const tableOf = new Map(config.resources.map((resource) => [resource.resourceId, resource]));
  const payout = randomUUID();
  const seeded: [Row[], Row][] = [];
  const seed = (table: string, record: Row) => {
    rowsOf(table).push(record);
    seeded.push([rowsOf(table), record]);
  };
  const reader = async (keys: string[]) => {
    const name = `dropdown-${randomUUID().slice(0, 8)}`;
    role(name, keys);
    return sessionOf(await account(name));
  };
  const targets = new Set<string>();
  try {
    seed("withdrawals", { id: payout, kind: "payout" });
    seed("withdrawals", { id: randomUUID(), kind: "sweep" });
    for (const source of config.resources) {
      for (const column of source.columns) {
        const target = column.foreignResource?.resourceId;
        if (!target) continue;
        targets.add(target);
        // A row in every target, so a list that answers is told from an empty one.
        const table = tableOf.get(target)!;
        if (rowsOf(table.table).length === 0)
          seed(table.table, { [table.columns.find((candidate) => candidate.primaryKey)!.name]: randomUUID() });
        const where = `${source.resourceId}.${column.name} -> ${target}`;
        const read = async (keys: string[]) =>
          (
            await call("/get_resource_foreign_data", {
              jar: await reader([`${source.resourceId}:list`, ...keys]),
              body: { resourceId: source.resourceId, column: column.name, limit: 50, offset: 0 },
            })
          ).body;
        assert.deepEqual(await read([]), { error: "Action is not allowed" }, where);
        const listed = await read([`${target}:list`]);
        assert.ok(listed.items?.length > 0, `${where}: ${JSON.stringify(listed)}`);
        if (["blockchains", "chains", "coins"].includes(target))
          assert.deepEqual(await read(["custom:reference.read"]), listed, `${where} by the reference data's key`);
        if (target === "withdrawals")
          assert.deepEqual(
            listed.items.map((item: { value: unknown }) => item.value),
            [payout],
            `${where} listed a sweep`,
          );
      }
    }
  } finally {
    for (const [rows, record] of seeded) rows.splice(rows.indexOf(record), 1);
  }
  for (const kind of ["withdrawals", "blockchains", "admin_users"])
    assert.ok(targets.has(kind), `no dropdown into ${kind}`);
});

// The password page asks for this rule in its field (userDoors.test.ts mounts it and reads the same two values).
test("the route's password rule is the one the password page's field asks for", () => {
  assert.equal(PASSWORD_MIN_LENGTH, 12);
  assert.equal(PASSWORD_PATTERN.regExp, "^(?=.*[A-Z])(?=.*[a-z])(?=.*[0-9]).+$");
});

// A money change asks for a fresh code even inside a session: none, a wrong one and a used one are refused; a fresh one
// confirms it and opens the plugin's window, in which the same browser's next changes need none and another's still do.
test("a money change takes a fresh second-factor code once, and the same browser needs none for five minutes", async () => {
  const { admin, AUTH } = await harness();
  const boss = await account("security_admin");
  const jar = await sessionOf(boss);
  const adminUser = { pk: boss.id, username: boss.email, dbUser: row(boss.id) } as never;
  // A public address: the plugin keys its window to the client's, and names none for a private one.
  const browser = { "x-forwarded-for": "8.8.8.8", "user-agent": "browser-a", "accept-language": "en" };
  const cookiesOfJar = () => [...jar].map(([key, value]) => ({ key, value }));
  // As a door asks it: inside a request a trusted proxy on this host forwarded, so its address header counts.
  const ask = async (headers: Record<string, string>, cookies = cookiesOfJar()) => {
    const set: string[] = [];
    const request = { headers: { ...browser, ...headers }, socket: { remoteAddress: "127.0.0.1" } };
    const refusal = await new Promise<string | null>((resolve, reject) =>
      auditSources(undefined, trustedProxiesOf({}))(
        request as never,
        { setHeader() {} } as never,
        () =>
          void stepUpRefusal(admin, adminUser, {
            headers: request.headers,
            cookies,
            response: { setHeader: (name, value) => void (name.toLowerCase() === "set-cookie" && set.push(value)) },
          }).then(resolve, reject),
      ),
    );
    return { refusal, set };
  };
  const code = (value: string) => ({ "x-step-up": JSON.stringify({ mode: "totp", result: value }) });

  assert.equal((await ask({})).refusal, STEP_UP_PROMPT);
  assert.equal((await ask(code(wrongCode(boss.secret!)))).refusal, WRONG_CODE);
  const token = { "x-step-up": JSON.stringify({ mode: "verifiedTotp", result: "x" }) };
  assert.equal((await ask(token)).refusal, STEP_UP_PROMPT, "a token this console never issues");
  assert.equal((await ask({ "x-step-up": "not json" })).refusal, STEP_UP_PROMPT);
  const fresh = totp(boss.secret!);
  const confirmed = await ask(code(fresh));
  assert.equal(confirmed.refusal, null);
  assert.equal((await ask(code(fresh))).refusal, REPLAYED_CODE, "a code confirms once");

  const grace = confirmed.set.find((cookie) => cookie.includes("TempSkip2FA_Modal_JWT"));
  assert.ok(grace, `the confirmed change opened no window: ${JSON.stringify(confirmed.set)}`);
  const [pair] = grace.split(";");
  const at = pair.indexOf("=");
  const withGrace = [...cookiesOfJar(), { key: pair.slice(0, at), value: pair.slice(at + 1) }];
  assert.equal((await ask({}, withGrace)).refusal, null, "the window covers the same browser");
  assert.equal((await ask({ "user-agent": "browser-b" }, withGrace)).refusal, STEP_UP_PROMPT, "another browser");
  const otherSession = withGrace.filter(({ key }) => key !== AUTH);
  assert.equal((await ask({}, otherSession)).refusal, STEP_UP_PROMPT, "the window is the session's");
  assert.equal(twoFactorOptions("testnet").stepUpMfaGracePeriodSeconds, STEP_UP_GRACE_SECONDS);
  assert.equal(STEP_UP_GRACE_SECONDS, 300);
});

const until = async (ready: () => boolean) => {
  for (let tries = 0; !ready(); tries += 1) {
    assert.ok(tries < 400, "nothing was asked");
    await new Promise((resolve) => setTimeout(resolve, 5));
  }
};

// The plugin's own dialog, in the tab that sent the write: its code check spends the code as sign-in does, and its answer
// takes only that check's token, so a code confirms once. A write from no console tab is refused.
test("an account write asks for a fresh code in the tab that sent it, and the dialog takes each code once", async (t) => {
  const { admin, AUTH } = await harness();
  const twoFactor = admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as { verifyAuto: Dialog };
  t.mock.method(twoFactor, "verifyAuto", realDialog!);
  const asked: { topic: string; data: { sessionId: string; actionDescription?: string } }[] = [];
  t.mock.method(admin.websocket, "publish", async (topic: string, data: never) => {
    if (!topic.endsWith("/resolve")) asked.push({ topic, data });
    return 1;
  });
  const boss = await account("security_admin");
  const jar = await sessionOf(boss);
  const member = await account("operator");
  const edit = (email: string, websocketClientId?: string) =>
    runWithRequestContext({ websocketClientId, remoteAddress: "127.0.0.1" }, () =>
      call("/update_record", { jar, body: { resourceId: "admin_users", recordId: member.id, record: { email } } }),
    );
  const answer = (sessionId: string, confirmationResult: unknown) =>
    call("/plugin/passkeys/resolveVerifyAuto", { jar, body: { confirmationResult, sessionsIds: [sessionId] } });

  const away = await edit("away@example.com");
  assert.match(String(away.body.error), /browser request context/, JSON.stringify(away.body));
  assert.equal(row(member.id).email, member.email, "a write from no tab went on");

  // A code sent straight to the answer would skip the fence: the dialog closes unconfirmed.
  const skipping = edit("skip@example.com", "tab-1");
  await until(() => asked.length === 1);
  assert.deepEqual(
    [asked[0].topic, asked[0].data.actionDescription],
    [`/user2fa/${boss.id}/tab-1`, `Change account ${member.email}`],
  );
  await answer(asked[0].data.sessionId, { mode: "totp", result: totp(boss.secret!) });
  assert.notEqual((await skipping).body.ok, true, "a code that skipped the fence confirmed a write");
  assert.equal(row(member.id).email, member.email);

  // A new account's dialog names its role, which a link could have filled in.
  const record = { email: "planted@example.com", role: "security_admin", password: PASSWORD };
  const planting = runWithRequestContext({ websocketClientId: "tab-1", remoteAddress: "127.0.0.1" }, () =>
    call("/create_record", { jar, body: { resourceId: "admin_users", record } }),
  );
  await until(() => asked.length === 2);
  const planted = asked.pop()!.data;
  assert.equal(planted.actionDescription, "Create security_admin account planted@example.com");
  await answer(planted.sessionId, { mode: "totp", result: totp(boss.secret!) });
  assert.notEqual((await planting).body.ok, true);

  const moving = edit("moved@example.com", "tab-1");
  await until(() => asked.length === 2);
  const code = totp(boss.secret!);
  const checked = await call(STEP_UP_CODE_PATH, { jar, body: { code } });
  assert.ok(checked.body.verifiedCodeToken, JSON.stringify(checked.body));
  assert.deepEqual((await call(STEP_UP_CODE_PATH, { jar, body: { code } })).body, { error: REPLAYED_CODE });
  const token = { mode: "verifiedTotp", result: checked.body.verifiedCodeToken };
  assert.equal((await answer(asked[1].data.sessionId, token)).body.ok, true);
  assert.equal((await moving).body.ok, true, "the confirmed write was refused");
  assert.equal(row(member.id).email, "moved@example.com");

  // The dialog listens on this account's topics only.
  const subscribe = admin.config.auth!.websocketTopicAuth!;
  const socket = await admin.auth.verify(jar.get(AUTH)!, "auth");
  assert.equal(await subscribe(`/user2fa/${boss.id}/tab-1`, socket as never), true);
  assert.equal(await subscribe(`/user2fa/${member.id}/tab-1`, socket as never), false, "another account's dialog");
});

// Each door the owner named for accounts, roles, second factors and AI client access: refused without a fresh code
// before any row or change, and on with one. A code in the request stands in for the dialog, as for an HTTP client.
test("each account, role, two-factor and AI client access door refuses without a fresh code and goes on with one", async (t) => {
  const { admin } = await harness();
  const twoFactor = admin.getPluginByClassName("TwoFactorsAuthPlugin") as unknown as { verifyAuto: Dialog };
  t.mock.method(twoFactor, "verifyAuto", realDialog!);
  const action = await resetAction();
  const connections = admin.resource("mcp_connections") as unknown as {
    asSystem(options: unknown): {
      create(record: Row): Promise<{ error?: string }>;
      update(id: string, updates: Row): Promise<{ error?: string }>;
    };
  };
  type Actor = Awaited<ReturnType<typeof account>>;
  type Door = { go(actor: Actor, headers: Record<string, string>): Promise<string | null>; changed(): boolean };
  // A body as each request parses it: AdminForth's hooks write into the one they are given.
  const through = async (path: string, actor: Actor, headers: Record<string, string>, body: unknown) => {
    const answer = await call(path, { jar: await sessionOf(actor), headers, body: structuredClone(body) });
    return answer.body?.ok === true ? null : String(answer.body?.error ?? answer.body?.error_description);
  };
  const asSystem = (actor: Actor, headers: Record<string, string>) =>
    connections.asSystem({ adminUser: { pk: actor.id, dbUser: row(actor.id) }, extra: { headers, cookies: [] } });
  const connection = (read_only: boolean) => {
    const id = randomUUID();
    rowsOf("mcp_connections").push({ id, name: `desk-${id.slice(0, 4)}`, read_only, user_id: randomUUID() });
    return id;
  };
  const doors: Record<string, () => Promise<Door>> = {
    "create an account": async () => {
      const email = `door-${randomUUID().slice(0, 8)}@example.com`;
      const record = { email, role: "observer", password: PASSWORD };
      return {
        go: (actor, headers) => through("/create_record", actor, headers, { resourceId: "admin_users", record }),
        changed: () => rowsOf("admin_users").some((candidate) => candidate.email === email),
      };
    },
    "change an account": async () => {
      const member = await account("operator");
      const record = { email: `moved-${member.id.slice(0, 8)}@example.com` };
      return {
        go: (actor, headers) =>
          through("/update_record", actor, headers, { resourceId: "admin_users", recordId: member.id, record }),
        changed: () => row(member.id).email === record.email,
      };
    },
    "delete an account": async () => {
      const member = await account("operator");
      return {
        go: (actor, headers) =>
          through("/delete_record", actor, headers, { resourceId: "admin_users", primaryKey: member.id }),
        changed: () => !rowsOf("admin_users").some((candidate) => candidate.id === member.id),
      };
    },
    "reset an account's second factor": async () => {
      const member = await account("operator");
      const body = { resourceId: "admin_users", actionId: action.id, recordId: member.id };
      return {
        go: (actor, headers) => through("/start_custom_action", actor, headers, body),
        changed: () => row(member.id)[TWO_FACTOR_SECRET] !== member.secret,
      };
    },
    "create a role": async () => {
      const name = `door_${randomUUID().slice(0, 8)}`;
      const record = { name, label: name, permissions: [] };
      return {
        go: (actor, headers) => through("/create_record", actor, headers, { resourceId: "admin_roles", record }),
        changed: () => rowsOf("admin_roles").some((candidate) => candidate.name === name),
      };
    },
    "change a role": async () => {
      const name = `door_${randomUUID().slice(0, 8)}`;
      role(name, []);
      const body = { resourceId: "admin_roles", recordId: name, record: { label: "Changed" } };
      return {
        go: (actor, headers) => through("/update_record", actor, headers, body),
        changed: () => rowsOf("admin_roles").find((candidate) => candidate.name === name)!.label === "Changed",
      };
    },
    "delete a role": async () => {
      const name = `door_${randomUUID().slice(0, 8)}`;
      role(name, []);
      return {
        go: (actor, headers) =>
          through("/delete_record", actor, headers, { resourceId: "admin_roles", primaryKey: name }),
        changed: () => !rowsOf("admin_roles").some((candidate) => candidate.name === name),
      };
    },
    "connect an AI client": async () => {
      const id = randomUUID();
      return {
        go: async (actor, headers) =>
          (await asSystem(actor, headers).create({ id, name: "desk", user_id: actor.id, read_only: false })).error ??
          null,
        changed: () => rowsOf("mcp_connections").some((candidate) => candidate.id === id),
      };
    },
    "give an AI client full access": async () => {
      const id = connection(true);
      return {
        go: async (actor, headers) => (await asSystem(actor, headers).update(id, { read_only: false })).error ?? null,
        changed: () => rowsOf("mcp_connections").find((candidate) => candidate.id === id)!.read_only === false,
      };
    },
    "approve an AI client's sign-in": async () => ({
      // Past the code, the plugin refuses this request as no sign-in it issued: its own answer, not the step-up's.
      go: async (actor, headers) => {
        const body = { request: "no-such-request", approved: true, readOnly: true };
        const answer = await call(CONSENT_PATH, { jar: await sessionOf(actor), headers, body });
        return answer.status === 403 ? String(answer.body?.error_description) : null;
      },
      changed: () => false,
    }),
  };
  for (const [name, make] of Object.entries(doors)) {
    const door = await make();
    const actor = await account("security_admin");
    const audits = rowsOf("audit_events").length;
    assert.match(String(await door.go(actor, {})), /browser request context/, `${name} went on without a code`);
    assert.equal(door.changed(), false, `${name} changed something without a code`);
    assert.equal(rowsOf("audit_events").length, audits, `${name} recorded a row without a code`);
    const code = { "x-step-up": JSON.stringify({ mode: "totp", result: totp(actor.secret!) }) };
    assert.equal(await door.go(actor, code), null, `${name} refused a fresh code`);
    if (name !== "approve an AI client's sign-in") assert.equal(door.changed(), true, `${name} did nothing`);
    const again = await make();
    assert.equal(await again.go(actor, code), REPLAYED_CODE, `${name} took a code twice`);
    assert.equal(again.changed(), false, `${name} went on with a used code`);
  }

  // Taking access away asks for none, and an OAuth sign-in's connection asked at its consent.
  const owner = await account("security_admin");
  assert.equal((await asSystem(owner, {}).update(connection(false), { read_only: true })).error ?? null, null);
  const grant = { id: randomUUID(), name: "agent", user_id: owner.id, read_only: true, oauth_client_id: "agent" };
  assert.equal((await asSystem(owner, {}).create(grant)).error ?? null, null);
});
