import assert from "node:assert/strict";
import test from "node:test";

import {
  bootstrapAdminUser,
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
