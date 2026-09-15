import test from "node:test";
import assert from "node:assert/strict";

import {
  CONSOLE_AUDIT_ACTION_PREFIX,
  actorOf,
  buildConsoleAuditRow,
  guardWithAudit,
  recordConsoleAudit,
  redactSecrets,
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

/**
 * `permissions` is what the authorize hook attaches, and it is what every gate
 * reads -- `dbUser.role` survives only because the audit row records it as
 * `actor_role`. The wildcard is deliberate here: these tests are about the
 * evidence a mutation writes, so the actor has to be one the identity doors'
 * own guards (lockout.ts: no last-administrator lockout, no handing out more
 * than you hold) do not refuse first. Those refusals have their own tests in
 * permissions.test.ts.
 */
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
  assert.deepEqual(row.metadata, { actor_role: "operator" });

  // The database stamps the time for this identity. Sending one would let a
  // skewed admin container reorder the trail.
  assert.ok(!("occurred_at" in row), "the console must not stamp occurred_at");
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

  // A session with only a primary key is still a named human.
  assert.equal(actorOf({ pk: "pk-1", dbUser: {} }), "pk-1");
});

test("a row whose target cannot be named is refused, not written as \"undefined\"", () => {
  // String(undefined) is "undefined", so trimming alone lets an absent id
  // through and produces evidence pointing at a record that does not exist.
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
  // The field NAMES survive — that is what makes the trail useful.
  assert.deepEqual((row.metadata as Record<string, unknown>).changed_fields, [
    "email",
    "password",
    "role",
  ]);
  assert.equal((row.after_state as Record<string, unknown>).role, "observer");

  assert.equal(redactSecrets(null), null);
  assert.deepEqual(redactSecrets({ safe: 1 }), { safe: 1 });
});

test("a mutation is refused when its evidence cannot be written", async () => {
  const refusing = sink({ ok: false, error: "permission denied for table audit_events" });
  const outcome = await guardWithAudit(refusing, {
    adminUser: humanSession,
    action: "admin_users.create",
    targetType: "admin_user",
    targetId: "abc",
  });
  assert.equal(outcome.ok, false);
  assert.match(String(outcome.error), /permission denied for table audit_events/);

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

  // And an unattributable session refuses the mutation instead of throwing
  // through AdminForth's hook.
  const unattributed = await guardWithAudit(sink(), {
    adminUser: {} as never,
    action: "admin_users.create",
    targetType: "admin_user",
    targetId: "abc",
  });
  assert.equal(unattributed.ok, false);
  assert.match(String(unattributed.error), /unattributed console action/);
});

test("every field of the row is a column the audit resource actually has", async () => {
  // The connector maps by declared column. A key that is not one is dropped
  // silently, which would turn "who did this" into NULL without any error —
  // the exact failure this whole path exists to prevent.
  const auditResource = (await import("./resources/audit_events.js")).default;
  const columns = new Set((auditResource.columns ?? []).map((column) => column.name));

  const row = buildConsoleAuditRow({
    adminUser: humanSession,
    action: "admin_users.create",
    targetType: "admin_user",
    targetId: "abc",
    after: { email: "new@example.com" },
    before: { email: "old@example.com" },
    metadata: { changed_fields: ["email"] },
  });
  for (const field of Object.keys(row)) {
    assert.ok(columns.has(field), `audit_events has no column ${field}`);
  }
  // And the columns the database fills for us are deliberately absent.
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
    indexer_profile: "base-sepolia-etherscan",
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
    indexer_profile: "base-sepolia-etherscan",
  });
  // The unrecognised field is still evidenced by name, so an operator can see
  // that something extra was submitted.
  assert.ok((entry.metadata.submitted_fields as string[]).includes("rpc_bearer_token"));
});

test("the admin_users hooks refuse to mutate without writing evidence first", async () => {
  const resource = (await import("./resources/adminuser.js")).default;
  const hooks = resource.hooks as any;

  /**
   * The world these hooks read: the audit sink they write to, plus the two
   * tables the lockout guard counts role administrators over (lockout.ts). Any
   * other resource id is a hook reaching somewhere this test does not model,
   * and says so rather than returning an empty stub.
   *
   * `admin-id` holds `*` and no change below touches it, so every edit and
   * delete here leaves a role administrator standing and the guard has nothing
   * to refuse. The refusal arm belongs to lockout.ts's own tests.
   */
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
          return { async list() { return tables[id]; } };
        },
      } as never,
    };
  };

  // create: the row lands, naming the human, and only then is the password hashed.
  // The record is the one AdminForth actually hands the hook — the browser's
  // body, with NO id: the id column is showIn.create=false and is filled by
  // fillOnCreate, which the connector runs after this hook. The evidence must
  // still name the account, so the hook claims the id itself.
  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const record: any = { email: "new@example.com", role: "observer", password: "Str0ngPassw0rd!" };
    const outcome = await hooks.create.beforeSave({
      record, adminUser: humanSession, resource, adminforth,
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
    // And that is the id the record keeps, so the trail joins to the row.
    assert.equal(record.id, rows[0].target_id);
    assert.ok(typeof record.password_hash === "string" && record.password_hash.length > 0);
  }

  // create: the audit write fails, so the mutation does not happen at all.
  {
    const { adminforth } = fakeAdminforth({ ok: false, error: "permission denied" });
    const record: any = { id: "new-id", email: "new@example.com", role: "observer", password: "Str0ngPassw0rd!" };
    const outcome = await hooks.create.beforeSave({
      record, adminUser: humanSession, resource, adminforth,
    });
    assert.equal(outcome.ok, false);
    assert.equal(record.password_hash, undefined, "the record was prepared despite refused evidence");
  }

  // edit and delete record too, and edit still refuses a self role change first.
  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const outcome = await hooks.edit.beforeSave({
      oldRecord: { id: "other-id", email: "old@example.com", role: "observer" },
      updates: { role: "operator" },
      adminUser: humanSession, resource, adminforth,
    });
    assert.deepEqual(outcome, { ok: true });
    assert.equal(rows[0].action, "admin_console.admin_users.edit");
    assert.equal(rows[0].actor_id, "ops@example.com");

    const selfEdit = await hooks.edit.beforeSave({
      oldRecord: { id: humanSession.dbUser.id, email: "ops@example.com", role: "operator" },
      updates: { role: "security_admin" },
      adminUser: humanSession, resource, adminforth,
    });
    assert.equal(selfEdit.ok, false);
    assert.equal(rows.length, 1, "a refused self-escalation still wrote an audit row");
  }
  {
    const { rows, adminforth } = fakeAdminforth({ ok: true });
    const outcome = await hooks.delete.beforeSave({
      record: { id: "gone-id", email: "gone@example.com", role: "operator" },
      adminUser: humanSession, adminforth,
    });
    assert.deepEqual(outcome, { ok: true });
    assert.equal(rows[0].action, "admin_console.admin_users.delete");
    assert.equal(rows[0].target_id, "gone-id");
  }
});
