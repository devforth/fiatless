import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  bootstrapAdminUser,
  describeGeneratedCredential,
  generateBootstrapPassword,
  DEFAULT_TESTNET_BOOTSTRAP_EMAIL,
  type AdminBootstrapRecord,
  type AdminBootstrapUsers,
} from "./bootstrapAdmin.js";

function usersFixture(initialCount: number): {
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
        return initialCount;
      },
      async create(record) {
        records.push(record);
        return { ok: true };
      },
    },
  };
}

test("existing users disable bootstrap without requiring credentials", async () => {
  const fixture = usersFixture(2);
  let hashCalls = 0;

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {},
    mode: "mainnet",
    async hashPassword() {
      hashCalls += 1;
      return "unused";
    },
  });

  assert.deepEqual(result, { status: "existing", userCount: 2 });
  assert.equal(fixture.countCalls(), 1);
  assert.equal(fixture.records.length, 0);
  assert.equal(hashCalls, 0);
});

test("an empty database requires both explicit bootstrap variables", async () => {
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
        mode: "mainnet",
        async hashPassword() {
          return "unused";
        },
      }),
      /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
    );
    assert.equal(fixture.records.length, 0);
  }
});

test("known credentials and mainnet passwords shorter than 16 characters fail closed", async () => {
  const rejectedPasswords = [
    "adminforth",
    "AdminForth-generated-secret-42!",
    "Aa1!abcdefghijk",
  ];

  for (const password of rejectedPasswords) {
    const fixture = usersFixture(0);
    await assert.rejects(
      bootstrapAdminUser({
        users: fixture.users,
        environment: {
          ADMINFORTH_BOOTSTRAP_EMAIL: "owner@example.com",
          ADMINFORTH_BOOTSTRAP_PASSWORD: password,
        },
        mode: "mainnet",
        async hashPassword() {
          return "unused";
        },
      }),
      /at least 16 characters|known or weak credential/,
    );
    assert.equal(fixture.records.length, 0);
  }
});

test("explicit strong values create exactly one superadmin with the injected hash", async () => {
  const fixture = usersFixture(0);
  const password = "7v!Kx9#Qp2@Lm8$Zr5";
  const seenPasswords: string[] = [];

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {
      ADMINFORTH_BOOTSTRAP_EMAIL: "security@example.com",
      ADMINFORTH_BOOTSTRAP_PASSWORD: password,
    },
    mode: "mainnet",
    async hashPassword(value) {
      seenPasswords.push(value);
      return "injected-password-hash";
    },
  });

  assert.deepEqual(result, { status: "created", email: "security@example.com" });
  assert.deepEqual(seenPasswords, [password]);
  assert.deepEqual(fixture.records, [
    {
      email: "security@example.com",
      password_hash: "injected-password-hash",
      role: "superadmin",
    },
  ]);
});

test("an unconfigured testnet stack mints a credential and reveals it exactly once", async () => {
  const fixture = usersFixture(0);

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {},
    mode: "testnet",
    async hashPassword(password) {
      return `hashed:${password}`;
    },
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
  });

  assert.equal(result.status, "created");
  assert.equal(fixture.records.length, 1);
  assert.equal(fixture.records[0].email, DEFAULT_TESTNET_BOOTSTRAP_EMAIL);
  assert.equal(fixture.records[0].role, "superadmin");
  if (result.status !== "created" || !result.generatedPassword) {
    throw new Error("a generated credential must be returned for the one-time reveal");
  }
  // The hash stored is the hash OF the revealed password: an operator can
  // actually sign in with what the banner printed.
  assert.equal(fixture.records[0].password_hash, `hashed:${result.generatedPassword}`);

  const reveal = describeGeneratedCredential(result);
  assert.ok(reveal && reveal.includes(result.generatedPassword));
  assert.ok(reveal.includes(DEFAULT_TESTNET_BOOTSTRAP_EMAIL));
});

test("mainnet never mints its own superadmin credential", async () => {
  const fixture = usersFixture(0);

  await assert.rejects(
    bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      mode: "mainnet",
      async hashPassword() {
        return "unused";
      },
      generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    }),
    /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
  );
  assert.equal(fixture.records.length, 0);
});

test("an operator-supplied credential is never echoed to the logs", async () => {
  const fixture = usersFixture(0);

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {
      ADMINFORTH_BOOTSTRAP_EMAIL: "owner@example.com",
      ADMINFORTH_BOOTSTRAP_PASSWORD: "Unique-Generated-Secret-42",
    },
    mode: "testnet",
    async hashPassword(password) {
      return `hashed:${password}`;
    },
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
  });

  assert.deepEqual(result, { status: "created", email: "owner@example.com" });
  assert.equal(describeGeneratedCredential(result), null);
});

test("every generated credential satisfies the strength rules it must pass", async () => {
  // The generator's alphabet is what makes this deterministic rather than
  // lucky: hex cannot contain "admin", so it can never collide with the
  // default email's local part. Iterating proves the property holds for real
  // randomness rather than for one hand-picked sample.
  for (let attempt = 0; attempt < 300; attempt += 1) {
    const fixture = usersFixture(0);
    const result = await bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      mode: "testnet",
      async hashPassword(password) {
        return `hashed:${password}`;
      },
      generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    });
    assert.equal(result.status, "created");
    assert.equal(fixture.records.length, 1);
  }
});

test("the shipped compose stack ships no bootstrap password of its own", () => {
  // The compose defaults once paired admin@fiatless.local with a password
  // containing "admin", which the identity rule above rejects — so the
  // documented `docker compose up` never created an administrator at all.
  const compose = readFileSync(
    new URL("../../deploy/local/compose.yml", import.meta.url),
    "utf8",
  );
  const passwordDefault = compose.match(
    /ADMINFORTH_BOOTSTRAP_PASSWORD:\s*\$\{ADMINFORTH_BOOTSTRAP_PASSWORD:-([^}]*)\}/,
  );
  assert.ok(passwordDefault, "compose must still declare ADMINFORTH_BOOTSTRAP_PASSWORD");
  assert.equal(
    passwordDefault[1],
    "",
    "compose must not ship a default admin password: an empty value makes first boot mint and reveal one",
  );
});
