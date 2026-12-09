import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  bootstrapAdminUser,
  describeGeneratedCredential,
  generateBootstrapPassword,
  DEFAULT_BOOTSTRAP_EMAIL,
  FIRST_PASSWORD_HOURS,
  type AdminBootstrapRecord,
  type AdminBootstrapUsers,
} from "./bootstrapAdmin.js";

// count() answers how many accounts exist now, so one fixture across two calls is a restart.
function usersFixture(
  initialCount: number,
  order: string[] = [],
): {
  users: AdminBootstrapUsers;
  records: AdminBootstrapRecord[];
  countCalls: () => number;
} {
  const records: AdminBootstrapRecord[] = [];
  let countCalls = 0;
  return {
    records,
    countCalls: () => countCalls,
    users: {
      async count() {
        countCalls += 1;
        return initialCount + records.length;
      },
      async create(record) {
        order.push("create");
        records.push(record);
        return { ok: true };
      },
    },
  };
}

// The container log, as index.ts writes a minted credential to it.
function log(order: string[] = []) {
  const lines: string[] = [];
  return {
    lines,
    revealPassword: (text: string) => {
      order.push("reveal");
      lines.push(text);
    },
  };
}

const minted = () => generateBootstrapPassword((size) => randomBytes(size));

test("existing users disable bootstrap without requiring credentials", async () => {
  const fixture = usersFixture(2);
  const shown = log();
  let hashCalls = 0;

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {},
    async hashPassword() {
      hashCalls += 1;
      return "unused";
    },
    generatePassword: minted,
    revealPassword: shown.revealPassword,
  });

  assert.deepEqual(result, { status: "existing", userCount: 2 });
  assert.equal(fixture.countCalls(), 1);
  assert.equal(fixture.records.length, 0);
  assert.equal(hashCalls, 0);
  assert.deepEqual(shown.lines, []);
});

test("without a way to mint and show a password, an empty database requires both explicit bootstrap variables", async () => {
  for (const environment of [
    {},
    { ADMINFORTH_BOOTSTRAP_EMAIL: "owner@example.com" },
    { ADMINFORTH_BOOTSTRAP_PASSWORD: "Unique-Generated-Secret-42" },
  ]) {
    const fixture = usersFixture(0);
    await assert.rejects(
      bootstrapAdminUser({
        users: fixture.users,
        environment,
        async hashPassword() {
          return "unused";
        },
      }),
      /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
    );
    assert.equal(fixture.records.length, 0);
  }
  // Nowhere to show it, nothing minted: a password nobody saw is an account nobody opens.
  const fixture = usersFixture(0);
  await assert.rejects(
    bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      hashPassword: async () => "unused",
      generatePassword: minted,
    }),
    /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
  );
  assert.equal(fixture.records.length, 0);
});

test("known credentials and passwords shorter than 16 characters fail closed", async () => {
  for (const password of ["adminforth", "AdminForth-generated-secret-42!", "Aa1!abcdefghijk"]) {
    const fixture = usersFixture(0);
    await assert.rejects(
      bootstrapAdminUser({
        users: fixture.users,
        environment: {
          ADMINFORTH_BOOTSTRAP_EMAIL: "owner@example.com",
          ADMINFORTH_BOOTSTRAP_PASSWORD: password,
        },
        async hashPassword() {
          return "unused";
        },
      }),
      /at least 16 characters\.$|known or weak credential/,
    );
    assert.equal(fixture.records.length, 0);
  }
});

test("explicit strong values create exactly one security admin with the injected hash, and nothing is shown", async () => {
  const fixture = usersFixture(0);
  const shown = log();
  const password = "7v!Kx9#Qp2@Lm8$Zr5";
  const seenPasswords: string[] = [];

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {
      ADMINFORTH_BOOTSTRAP_EMAIL: "security@example.com",
      ADMINFORTH_BOOTSTRAP_PASSWORD: password,
    },
    async hashPassword(value) {
      seenPasswords.push(value);
      return "injected-password-hash";
    },
    generatePassword: minted,
    revealPassword: shown.revealPassword,
  });

  assert.deepEqual(result, { status: "created", email: "security@example.com", generated: false });
  assert.deepEqual(seenPasswords, [password]);
  // SC-6: a password from the environment sits in a file; it too only sets the account's own.
  assert.deepEqual(fixture.records, [
    {
      email: "security@example.com",
      password_hash: "injected-password-hash",
      role: "security_admin",
      password_change_required: true,
      // Nobody printed it, so nothing ends it but the change.
      first_password_expires_at: null,
    },
  ]);
  assert.deepEqual(shown.lines, [], "an operator-supplied password reached the log");
});

test("an unconfigured first start mints a password and shows it once in the log, before the account exists", async () => {
  const order: string[] = [];
  const fixture = usersFixture(0, order);
  const shown = log(order);

  const before = Date.now();
  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {},
    async hashPassword(password) {
      return `hashed:${password}`;
    },
    generatePassword: minted,
    revealPassword: shown.revealPassword,
  });
  const after = Date.now();

  assert.deepEqual(result, { status: "created", email: DEFAULT_BOOTSTRAP_EMAIL, generated: true });
  assert.deepEqual(order, ["reveal", "create"], "the account existed before its password was shown");
  assert.equal(fixture.records.length, 1);
  assert.equal(fixture.records[0].email, DEFAULT_BOOTSTRAP_EMAIL);
  assert.equal(fixture.records[0].role, "security_admin");
  // SC-6: the printed password signs in once, to set the account's own, and the log says so.
  assert.equal(fixture.records[0].password_change_required, true);
  assert.match(
    describeGeneratedCredential(DEFAULT_BOOTSTRAP_EMAIL, "x"),
    /It signs in once, to set your\n.*own password; the next sign-in sets up an authenticator app\./,
  );
  // FIRST-PASSWORD: unused, it signs in for a day from when it was printed, and the log says so.
  const expires = Date.parse(String(fixture.records[0].first_password_expires_at));
  assert.ok(
    expires >= before + FIRST_PASSWORD_HOURS * 3_600_000 && expires <= after + FIRST_PASSWORD_HOURS * 3_600_000,
    `expires at ${fixture.records[0].first_password_expires_at}`,
  );
  assert.equal(FIRST_PASSWORD_HOURS, 24);
  assert.match(
    describeGeneratedCredential(DEFAULT_BOOTSTRAP_EMAIL, "x"),
    /Unused, it stops working in\n {2}24 hours, and a start after that prints a new one\./,
  );
  // The shown password is the one the stored hash is of, so it really signs in.
  const password = fixture.records[0].password_hash.replace(/^hashed:/, "");
  assert.match(password, /^[0-9a-f]{48}$/);
  assert.equal(shown.lines.length, 1);
  assert.equal(shown.lines[0], describeGeneratedCredential(DEFAULT_BOOTSTRAP_EMAIL, password));
  assert.equal(shown.lines[0].split(password).length, 2, "the password is printed exactly once");
  assert.ok(shown.lines[0].includes(DEFAULT_BOOTSTRAP_EMAIL));
});

test("a restart shows the password never again and mints no other", async () => {
  const fixture = usersFixture(0);
  const shown = log();
  const boot = () =>
    bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      async hashPassword(password) {
        return `hashed:${password}`;
      },
      generatePassword: minted,
      revealPassword: shown.revealPassword,
    });

  assert.equal((await boot()).status, "created");
  for (let restart = 0; restart < 3; restart += 1) {
    assert.deepEqual(await boot(), { status: "existing", userCount: 1 });
  }
  assert.equal(shown.lines.length, 1, "a later start printed a password");
  assert.equal(fixture.records.length, 1);
});

// FIRST-PASSWORD: a start finds the only account's printed password expired unused (the database drops it, Go's
// TestDatabaseRoleBoundaryDropsOnlyAnExpiredPrintedFirstAccount): its account is made again with a new one, printed
// once. Any other start keeps every account and prints nothing.
test("a printed password that expired unused is printed anew at the next start; nothing else is", async () => {
  for (const [accounts, dropped, printed] of [
    [1, true, true],
    [1, false, false],
    [2, true, false],
  ] as const) {
    const records: AdminBootstrapRecord[] = [];
    const asked: string[] = [];
    const shown = log();
    const result = await bootstrapAdminUser({
      users: {
        count: async () => accounts + records.length,
        create: async (record) => {
          records.push(record);
          return { ok: true };
        },
        dropExpiredFirst: async () => {
          asked.push("drop");
          return dropped;
        },
      },
      environment: {},
      hashPassword: async (password) => `hashed:${password}`,
      generatePassword: minted,
      revealPassword: shown.revealPassword,
    });
    const label = `${accounts} account(s), drop ${dropped}`;
    assert.equal(result.status, printed ? "created" : "existing", label);
    assert.equal(shown.lines.length, printed ? 1 : 0, `${label}: printed ${shown.lines.length}`);
    assert.equal(records.length, printed ? 1 : 0, label);
    // A second account means someone signed in: the expired first one is never dropped then.
    assert.deepEqual(asked, accounts === 1 ? ["drop"] : [], label);
    if (printed) {
      assert.equal(records[0].password_hash, `hashed:${shown.lines[0].match(/password: ([0-9a-f]{48})/)![1]}`);
      assert.ok(Date.parse(String(records[0].first_password_expires_at)) > Date.now());
    }
  }
});

test("the email alone is the operator's: the minted password goes with it", async () => {
  const fixture = usersFixture(0);
  const shown = log();
  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: { ADMINFORTH_BOOTSTRAP_EMAIL: " owner@example.com " },
    async hashPassword(password) {
      return `hashed:${password}`;
    },
    generatePassword: minted,
    revealPassword: shown.revealPassword,
  });
  assert.deepEqual(result, { status: "created", email: "owner@example.com", generated: true });
  assert.match(shown.lines[0], /email: {4}owner@example\.com\n/);
});

test("a first account that cannot be created after its password was shown stops the start", async () => {
  const shown = log();
  await assert.rejects(
    bootstrapAdminUser({
      users: {
        count: async () => 0,
        create: async () => ({ ok: false, error: "duplicate key value violates unique constraint" }),
      },
      environment: {},
      hashPassword: async (password) => `hashed:${password}`,
      generatePassword: minted,
      revealPassword: shown.revealPassword,
    }),
    /^Error: Failed to create the bootstrap AdminForth security admin: duplicate key value violates unique constraint$/,
  );
  assert.equal(shown.lines.length, 1);
});

test("every generated credential satisfies the strength rules it must pass", async () => {
  // Iterated to prove the property for real randomness, not for one hand-picked sample.
  for (let attempt = 0; attempt < 300; attempt += 1) {
    const fixture = usersFixture(0);
    const result = await bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      async hashPassword(password) {
        return `hashed:${password}`;
      },
      generatePassword: minted,
      revealPassword: log().revealPassword,
    });
    assert.equal(result.status, "created");
    assert.equal(fixture.records.length, 1);
  }
});

test("one rule on every network: the bootstrap knows no mode, and the console prints a minted password to stdout", () => {
  assert.doesNotMatch(
    readFileSync(new URL("./bootstrapAdmin.ts", import.meta.url), "utf8"),
    /mainnet|testnet|\bmode\b/i,
  );
  const index = readFileSync(new URL("./index.ts", import.meta.url), "utf8");
  const call = index.slice(
    index.indexOf("await bootstrapAdminUser({"),
    index.indexOf("});", index.indexOf("await bootstrapAdminUser({")),
  );
  assert.match(call, /revealPassword: \(text\) => console\.log\(text\),/);
  assert.doesNotMatch(call, /\bmode\b|writeFile|homedir/);
});
