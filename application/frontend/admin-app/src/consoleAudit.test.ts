import test from "node:test";
import assert from "node:assert/strict";

import {
  AUDIT_UNWRITTEN,
  CONSOLE_AUDIT_ACTION_PREFIX,
  actorOf,
  auditSource,
  auditSources,
  buildConsoleAuditRow,
  guardWithAudit,
  recordConsoleAudit,
  redactSecrets,
  sourceIpOf,
  throughTrustedProxy,
  trustedProxiesOf,
} from "./consoleAudit.js";
import { blockchainConfigurationAudit } from "./api/fiatless.js";

function sink(result: { ok: boolean; error?: string } = { ok: true }) {
  const rows: Array<Record<string, unknown>> = [];
  return {
    rows,
    async create(record: Record<string, unknown>) {
      rows.push(record);
      return result;
    },
  };
}

// Wildcard on purpose: these tests are about evidence, so the lockout guards must not refuse the actor first.
const humanSession = {
  pk: "9f6c1d20-0000-4000-8000-000000000001",
  dbUser: { id: "9f6c1d20-0000-4000-8000-000000000001", email: "ops@example.com", role: "operator" },
  permissions: ["*"],
};

test("a console audit row names the human, not the service key", () => {
  const row = buildConsoleAuditRow(
    {
      adminUser: humanSession,
      action: "admin_users.create",
      targetType: "admin_user",
      targetId: "abc",
      after: { email: "new@example.com", role: "observer" },
    },
    "11111111-0000-4000-8000-000000000000",
  );

  assert.equal(row.id, "11111111-0000-4000-8000-000000000000");
  assert.equal(row.actor_type, "admin_user");
  assert.equal(row.actor_id, "ops@example.com");
  assert.equal(row.action, "admin_console.admin_users.create");
  assert.equal(row.target_type, "admin_user");
  assert.equal(row.target_id, "abc");
  assert.deepEqual(row.after_state, { email: "new@example.com", role: "observer" });
  assert.equal(row.before_state, null);
  assert.deepEqual(row.metadata, { actor_role: "operator", actor_account_id: humanSession.dbUser.id });

  // The database stamps the time: a skewed container clock would reorder the trail.
  assert.ok(!("occurred_at" in row), "the console must not stamp occurred_at");
});

// An account that may edit accounts could rename itself to look like another, act, and rename back.
test("a person's row names the account by its id too, which a rename cannot change; the console's own rows name none", () => {
  const entry = { action: "admin_users.edit", targetType: "admin_user", targetId: "abc" };
  for (const email of ["ops@example.com", "owner@example.com"]) {
    const row = buildConsoleAuditRow({
      ...entry,
      adminUser: { ...humanSession, dbUser: { ...humanSession.dbUser, email } },
    });
    assert.equal(row.actor_id, email);
    assert.equal((row.metadata as Record<string, unknown>).actor_account_id, humanSession.dbUser.id);
  }
  // Recorded beside what the door wrote, never left to it.
  const claimed = buildConsoleAuditRow({ ...entry, adminUser: humanSession, metadata: { actor_account_id: "forged" } });
  assert.equal((claimed.metadata as Record<string, unknown>).actor_account_id, humanSession.dbUser.id);
  const startup = buildConsoleAuditRow({ ...entry, adminUser: { pk: "console-startup" } });
  assert.deepEqual(startup.metadata, { actor_role: null });
});

test("an already-namespaced action is not double-prefixed", () => {
  const row = buildConsoleAuditRow({
    adminUser: humanSession,
    action: `${CONSOLE_AUDIT_ACTION_PREFIX}blockchains.configure`,
    targetType: "blockchain",
    targetId: "56",
  });
  assert.equal(row.action, "admin_console.blockchains.configure");
});

test("an unattributable session is refused rather than recorded as nobody", () => {
  for (const session of [
    {},
    { dbUser: {} },
    { dbUser: { email: "" } },
    { dbUser: { email: "   " } },
    { pk: null, dbUser: { email: null, id: null } },
  ]) {
    assert.throws(() => actorOf(session as never), /unattributed console action/);
    assert.throws(
      () =>
        buildConsoleAuditRow({
          adminUser: session as never,
          action: "admin_users.delete",
          targetType: "admin_user",
          targetId: "abc",
        }),
      /unattributed console action/,
    );
  }

  assert.equal(actorOf({ pk: "pk-1", dbUser: {} }), "pk-1");
});

test('a row whose target cannot be named is refused, not written as "undefined"', () => {
  // String(undefined) is "undefined", so trimming alone would let an absent id through.
  for (const targetId of [undefined, null, "", "   "]) {
    assert.throws(
      () =>
        buildConsoleAuditRow({
          adminUser: humanSession,
          action: "admin_users.create",
          targetType: "admin_user",
          targetId: targetId as never,
        }),
      /requires a target type and id/,
      `targetId ${String(targetId)} was accepted`,
    );
  }
});

test("secrets never reach the audit table", () => {
  const plaintext = "7v!Kx9#Qp2@Lm8$Zr5";
  const row = buildConsoleAuditRow({
    adminUser: humanSession,
    action: "admin_users.edit",
    targetType: "admin_user",
    targetId: "abc",
    before: { email: "old@example.com", password_hash: "argon2id$..." },
    after: { email: "new@example.com", password: plaintext, role: "observer" },
    metadata: { changed_fields: ["email", "password", "role"] },
  });

  const serialized = JSON.stringify(row);
  assert.ok(!serialized.includes(plaintext), "the plaintext password was written to the audit row");
  assert.ok(!serialized.includes("argon2id"), "the password hash was written to the audit row");
  assert.equal((row.after_state as Record<string, unknown>).password, "[redacted]");
  assert.equal((row.before_state as Record<string, unknown>).password_hash, "[redacted]");
  assert.deepEqual((row.metadata as Record<string, unknown>).changed_fields, ["email", "password", "role"]);
  assert.equal((row.after_state as Record<string, unknown>).role, "observer");

  assert.equal(redactSecrets(null), null);
  assert.deepEqual(redactSecrets({ safe: 1 }), { safe: 1 });
});

// Names were redacted at the top level only.
test("a secret-named value is redacted at any depth, and other values keep their own form", () => {
  const at = new Date("2026-11-22T00:00:00Z");
  assert.deepEqual(
    redactSecrets({
      rate_sources: { kraken: { pair: "XBTUSD", api_secret: "SENTINEL-1" } },
      keys: [{ token: "SENTINEL-2", name: "a" }, ["plain", { password: "SENTINEL-3" }]],
      at,
      count: 2,
    }),
    {
      rate_sources: { kraken: { pair: "XBTUSD", api_secret: "[redacted]" } },
      keys: [{ token: "[redacted]", name: "a" }, ["plain", { password: "[redacted]" }]],
      at,
      count: 2,
    },
  );
  // The top level is a row however it was built: its names are read whatever its prototype.
  const row = Object.assign(Object.create({ kind: "connector row" }), {
    email: "a@example.com",
    password_hash: "SENTINEL-5",
  });
  assert.deepEqual(redactSecrets(row), { email: "a@example.com", password_hash: "[redacted]" });
  // A member named __proto__ stays data: it neither sets the copy's prototype nor survives as a secret.
  const parsed = JSON.parse('{"__proto__": {"secret": "SENTINEL-4"}}');
  const kept = redactSecrets(parsed)!;
  assert.equal(Object.getPrototypeOf(kept), Object.prototype);
  assert.ok(!JSON.stringify(kept).includes("SENTINEL-4"));
});

// A 300-character coin code made the insert fail in varchar(255).
test("a target id longer than its column is cut to the column's 255 characters, counted as PostgreSQL counts them", () => {
  const entry = (targetId: string) =>
    buildConsoleAuditRow({
      adminUser: humanSession,
      action: "rate_sources.configure",
      targetType: "rate_source",
      targetId,
    });
  assert.equal(entry("x".repeat(300)).target_id, "x".repeat(255));
  assert.equal(entry("x".repeat(255)).target_id, "x".repeat(255));
  // One character to PostgreSQL, two UTF-16 units to JavaScript.
  assert.equal(entry("𝔵".repeat(300)).target_id, "𝔵".repeat(255));
});

// The store's own words went back to the operator in the 503.
test("a mutation is refused when its evidence cannot be written, in fixed words, the cause kept for the log", async (t) => {
  const logged = t.mock.method(console, "error", () => {});
  const refusing = sink({ ok: false, error: "permission denied for table audit_events" });
  const outcome = await guardWithAudit(refusing, {
    adminUser: humanSession,
    action: "admin_users.create",
    targetType: "admin_user",
    targetId: "abc",
  });
  assert.deepEqual(outcome, { ok: false, error: AUDIT_UNWRITTEN });
  assert.match(
    String(logged.mock.calls.at(-1)?.arguments[0]),
    /admin_console\.admin_users\.create was not written: permission denied for table audit_events/,
  );
  const throwing = {
    async create(): Promise<{ ok: boolean }> {
      throw new Error("value too long for type character varying(255)");
    },
  };
  assert.deepEqual(
    await guardWithAudit(throwing, { adminUser: humanSession, action: "x.y", targetType: "t", targetId: "abc" }),
    { ok: false, error: AUDIT_UNWRITTEN },
  );
  assert.match(String(logged.mock.calls.at(-1)?.arguments[0]), /varying\(255\)/);

  await assert.rejects(
    recordConsoleAudit(refusing, {
      adminUser: humanSession,
      action: "admin_users.create",
      targetType: "admin_user",
      targetId: "abc",
    }),
    /Could not record console audit evidence/,
  );

  const accepting = sink();
  assert.deepEqual(
    await guardWithAudit(accepting, {
      adminUser: humanSession,
      action: "admin_users.create",
      targetType: "admin_user",
      targetId: "abc",
    }),
    { ok: true },
  );
  assert.equal(accepting.rows.length, 1);

  const unattributed = await guardWithAudit(sink(), {
    adminUser: {} as never,
    action: "admin_users.create",
    targetType: "admin_user",
    targetId: "abc",
  });
  assert.equal(unattributed.ok, false);
  assert.match(String(unattributed.error), /unattributed console action/);
});

// The terminator's header when the deployment names one and a trusted proxy sent it; a list's last entry is what the
// terminator itself added.
test("an audit row's source address is the named header's from a trusted proxy, else the peer's, and only an address", () => {
  const req = (headers: Record<string, string>, remoteAddress?: string) =>
    ({ headers, socket: { remoteAddress } }) as never;
  const proxies = trustedProxiesOf({ CONSOLE_TRUSTED_PROXIES: "10.0.0.0/24" });
  assert.equal(sourceIpOf(req({}, "::ffff:10.0.0.5")), "10.0.0.5");
  assert.equal(sourceIpOf(req({}, "2001:db8::1")), "2001:db8::1");
  assert.equal(
    sourceIpOf(req({ "x-forwarded-for": "203.0.113.9" }, "10.0.0.5"), undefined, proxies),
    "10.0.0.5",
    "an unnamed header is a claim",
  );
  assert.equal(sourceIpOf(req({ "x-real-ip": "203.0.113.9" }, "10.0.0.5"), "X-Real-IP", proxies), "203.0.113.9");
  assert.equal(sourceIpOf(req({ "x-real-ip": "203.0.113.9" }, "::ffff:10.0.0.5"), "X-Real-IP", proxies), "203.0.113.9");
  assert.equal(
    sourceIpOf(req({ "x-forwarded-for": "198.51.100.1, 203.0.113.9" }, "10.0.0.5"), "X-Forwarded-For", proxies),
    "203.0.113.9",
  );
  // From any other peer the header is that peer's own claim: the row names the peer.
  for (const peer of ["10.0.1.5", "198.51.100.7", "::1"]) {
    assert.equal(sourceIpOf(req({ "x-real-ip": "203.0.113.9" }, peer), "X-Real-IP", proxies), peer, peer);
  }
  assert.equal(sourceIpOf(req({ "x-real-ip": "203.0.113.9" }, "10.0.0.5"), "X-Real-IP"), "10.0.0.5", "no proxy set");
  // inet would refuse anything else, and the door with it: no address is written instead.
  for (const header of ["", "not an address", "203.0.113.9; DROP", "unknown"]) {
    assert.equal(sourceIpOf(req({ "x-real-ip": header }, "10.0.0.5"), "X-Real-IP", proxies), null, header);
  }
  assert.equal(sourceIpOf(req({}, undefined)), null);
});

test("the trusted proxies are loopback and the console's own networks, unless the setting names others", () => {
  const entry = (cidr: string, internal = false) => ({ cidr, internal }) as never;
  const own = { lo: [entry("127.0.0.1/8", true)], eth0: [entry("172.20.0.5/16"), entry("fd00:20::5/64")] };
  const holds = (list: ReturnType<typeof trustedProxiesOf>, address: string) =>
    list.check(address, address.includes(":") ? "ipv6" : "ipv4");
  const unset = trustedProxiesOf({}, own);
  for (const address of ["127.0.0.1", "127.9.9.9", "::1", "172.20.0.1", "172.20.255.9", "fd00:20::1"]) {
    assert.ok(holds(unset, address), address);
  }
  for (const address of ["172.21.0.1", "10.0.0.1", "192.168.1.1", "203.0.113.9", "fd00:21::1"]) {
    assert.ok(!holds(unset, address), address);
  }
  // Named: exactly those, loopback no longer among them.
  const named = trustedProxiesOf({ CONSOLE_TRUSTED_PROXIES: " 10.42.0.0/16 , 2001:db8::7 " }, own);
  for (const address of ["10.42.3.4", "2001:db8::7"]) assert.ok(holds(named, address), address);
  for (const address of ["127.0.0.1", "172.20.0.1", "10.43.0.1", "2001:db8::8"]) {
    assert.ok(!holds(named, address), address);
  }
  for (const value of ["10.0.0.0/33", "proxy.example", "10.0.0.0/8,", "10.0.0.0/8/1", "::/129", "10.0.0.1 /24"]) {
    assert.throws(
      () => trustedProxiesOf({ CONSOLE_TRUSTED_PROXIES: value }, own),
      /^Error: CONSOLE_TRUSTED_PROXIES must list IP addresses or CIDR ranges, separated by commas\.$/,
      value,
    );
  }
});

test("a request through a trusted proxy is marked so; any other, and none at all, is not", async () => {
  const proxies = trustedProxiesOf({ CONSOLE_TRUSTED_PROXIES: "192.0.2.0/24" });
  const through = (remoteAddress: string) =>
    new Promise<boolean>((resolve) =>
      auditSources("X-Real-IP", proxies)(
        { headers: {}, socket: { remoteAddress } } as never,
        { setHeader() {} } as never,
        () => resolve(throughTrustedProxy()),
      ),
    );
  assert.equal(await through("192.0.2.4"), true);
  assert.equal(await through("198.51.100.4"), false);
  assert.equal(throughTrustedProxy(), false);
});

test("a row written outside a request names no source; inside one it names the request's", async () => {
  assert.equal(auditSource(), null);
  const outside = buildConsoleAuditRow({ adminUser: humanSession, action: "x.y", targetType: "t", targetId: "abc" });
  for (const field of ["request_id", "source_ip", "user_agent"]) assert.ok(!(field in outside), field);
  const headers: Record<string, string> = {};
  const res = {
    setHeader(name: string, value: string) {
      headers[name] = value;
    },
  };
  const req = { headers: { "user-agent": "x".repeat(600) }, socket: { remoteAddress: "192.0.2.4" } };
  const inside = await new Promise<Record<string, unknown>>((resolve) =>
    auditSources()(req as never, res as never, () => {
      resolve(buildConsoleAuditRow({ adminUser: humanSession, action: "x.y", targetType: "t", targetId: "abc" }));
    }),
  );
  assert.equal(inside.source_ip, "192.0.2.4");
  assert.equal(inside.user_agent, "x".repeat(512));
  assert.equal(inside.request_id, headers["X-Request-ID"]);
});

test("every field of the row is a column the audit resource actually has", async () => {
  // The connector silently drops keys that are not declared columns, which would blank "who did this".
  const auditResource = (await import("./resources/audit_events.js")).default;
  const columns = new Set((auditResource.columns ?? []).map((column) => column.name));

  // Inside a request, so the source fields are among them.
  const row = await new Promise<Record<string, unknown>>((resolve) =>
    auditSources()(
      { headers: { "user-agent": "ua" }, socket: { remoteAddress: "192.0.2.4" } } as never,
      { setHeader() {} } as never,
      () =>
        resolve(
          buildConsoleAuditRow({
            adminUser: humanSession,
            action: "admin_users.create",
            targetType: "admin_user",
            targetId: "abc",
            after: { email: "new@example.com" },
            before: { email: "old@example.com" },
            metadata: { changed_fields: ["email"] },
          }),
        ),
    ),
  );
  assert.ok("source_ip" in row && "user_agent" in row && "request_id" in row);
  for (const field of Object.keys(row)) {
    assert.ok(columns.has(field), `audit_events has no column ${field}`);
  }
  for (const field of ["occurred_at", "created_at"]) {
    assert.ok(columns.has(field), `audit_events lost its ${field} column`);
    assert.ok(!(field in row), `the console must not send ${field}`);
  }
});

test("network configuration records which network, without its credentials", () => {
  const entry = blockchainConfigurationAudit(humanSession as never, {
    name: "Base Sepolia",
    symbol: "ETH",
    chain_id: 84532,
    native_decimals: 18,
    slip44: 60,
    signer_profile: "treasury-testnet",
    node_profile: "base-sepolia-primary",
    rpc_bearer_token: "super-secret",
    explorer_url: "https://sepolia.basescan.org",
  });

  assert.equal(entry.targetId, "84532");
  assert.equal(entry.targetType, "blockchain");
  const serialized = JSON.stringify(buildConsoleAuditRow(entry as never));
  assert.ok(!serialized.includes("super-secret"), "a request credential reached the audit row");
  assert.deepEqual(entry.after, {
    name: "Base Sepolia",
    symbol: "ETH",
    chain_id: 84532,
    native_decimals: 18,
    slip44: 60,
    signer_profile: "treasury-testnet",
    node_profile: "base-sepolia-primary",
  });
  assert.ok((entry.metadata.submitted_fields as string[]).includes("rpc_bearer_token"));
});

test("the admin_users hooks refuse to mutate without writing evidence first", async () => {
  const resource = (await import("./resources/adminuser.js")).default;
  const hooks = resource.hooks as any;

  // admin-id holds * and is never touched, so the lockout guard has nothing to refuse here.
  const fakeAdminforth = (sinkResult: { ok: boolean; error?: string }) => {
    const rows: Array<Record<string, unknown>> = [];
    const tables: Record<string, unknown[]> = {
      admin_users: [
        { id: "admin-id", role: "security_admin" },
        { id: humanSession.dbUser.id, role: "operator" },
        { id: "other-id", role: "observer" },
        { id: "gone-id", role: "operator" },
      ],
      admin_roles: [
        { name: "security_admin", permissions: ["*"] },
        { name: "operator", permissions: ["admin_users:list"] },
        { name: "observer", permissions: [] },
      ],
    };
    return {
      rows,
      adminforth: {
        resource(id: string) {
          if (id === "audit_events") {
            return {
              async create(record: Record<string, unknown>) {
                rows.push(record);
                return sinkResult;
              },
            };
          }
          assert.ok(id in tables, `a hook read the unmodelled resource "${id}"`);
          return {
            async list() {
              return tables[id];
            },
          };
        },
        // The person confirms each write's fresh code (twoFactor.test.ts asks for it).
        getPluginByClassName: () => ({ verify: async () => ({ ok: true }) }),
      } as never,
    };
  };

  // AdminForth hands create hooks the record without its id (fillOnCreate runs later), so the hook claims one for the evidence.
  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const record: any = { email: "new@example.com", role: "observer", password: "Str0ngPassw0rd!" };
    const outcome = await hooks.create.beforeSave({
      record,
      adminUser: humanSession,
      resource,
      adminforth,
    });
    assert.deepEqual(outcome, { ok: true });
    assert.equal(rows.length, 1);
    assert.equal(rows[0].actor_id, "ops@example.com");
    assert.equal(rows[0].action, "admin_console.admin_users.create");
    assert.match(
      String(rows[0].target_id),
      /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/,
      "the audit row does not name the account that was created",
    );
    assert.equal(record.id, rows[0].target_id);
    assert.ok(typeof record.password_hash === "string" && record.password_hash.length > 0);
  }

  {
    const { adminforth } = fakeAdminforth({ ok: false, error: "permission denied" });
    const record: any = { id: "new-id", email: "new@example.com", role: "observer", password: "Str0ngPassw0rd!" };
    const outcome = await hooks.create.beforeSave({
      record,
      adminUser: humanSession,
      resource,
      adminforth,
    });
    assert.equal(outcome.ok, false);
    assert.equal(record.password_hash, undefined, "the record was prepared despite refused evidence");
  }

  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const outcome = await hooks.edit.beforeSave({
      oldRecord: { id: "other-id", email: "old@example.com", role: "observer" },
      updates: { role: "operator" },
      adminUser: humanSession,
      resource,
      adminforth,
    });
    assert.deepEqual(outcome, { ok: true });
    assert.equal(rows[0].action, "admin_console.admin_users.edit");
    assert.equal(rows[0].actor_id, "ops@example.com");

    const selfEdit = await hooks.edit.beforeSave({
      oldRecord: { id: humanSession.dbUser.id, email: "ops@example.com", role: "operator" },
      updates: { role: "security_admin" },
      adminUser: humanSession,
      resource,
      adminforth,
    });
    assert.equal(selfEdit.ok, false);
    assert.equal(rows.length, 1, "a refused self-escalation still wrote an audit row");
  }
  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const outcome = await hooks.delete.beforeSave({
      record: { id: "gone-id", email: "gone@example.com", role: "operator" },
      adminUser: humanSession,
      adminforth,
    });
    assert.deepEqual(outcome, { ok: true });
    assert.equal(rows[0].action, "admin_console.admin_users.delete");
    assert.equal(rows[0].target_id, "gone-id");
  }
});
