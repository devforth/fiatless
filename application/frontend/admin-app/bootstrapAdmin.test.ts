import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { lstat, mkdtemp, readFile, rm, stat, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import {
  FIRST_BOOT_CREDENTIAL_FILE,
  bootstrapAdminUser,
  describeGeneratedCredential,
  generateBootstrapPassword,
  writeCredentialFile,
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

test("explicit strong values create exactly one security admin with the injected hash", async () => {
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
      role: "security_admin",
    },
  ]);
});

// Where index.ts keeps a minted credential: recorded here, in a file there.
function keeper() {
  const kept: { email: string; password: string }[] = [];
  return {
    kept,
    keepPassword: async (email: string, password: string) => {
      kept.push({ email, password });
      return "/home/node/fiatless-first-boot-credential.txt";
    },
  };
}

test("an unconfigured testnet stack mints a credential, keeps it out of the log and says where it is", async () => {
  const fixture = usersFixture(0);
  const { kept, keepPassword } = keeper();

  const result = await bootstrapAdminUser({
    users: fixture.users,
    environment: {},
    mode: "testnet",
    async hashPassword(password) {
      return `hashed:${password}`;
    },
    generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    keepPassword,
  });

  assert.equal(result.status, "created");
  assert.equal(fixture.records.length, 1);
  assert.equal(fixture.records[0].email, DEFAULT_TESTNET_BOOTSTRAP_EMAIL);
  assert.equal(fixture.records[0].role, "security_admin");
  assert.equal(kept.length, 1);
  // The stored hash is of the kept password, so the kept credential really signs in.
  assert.equal(fixture.records[0].password_hash, `hashed:${kept[0].password}`);
  assert.equal(kept[0].email, DEFAULT_TESTNET_BOOTSTRAP_EMAIL);

  const reveal = describeGeneratedCredential(result);
  assert.ok(reveal, "the first boot says nothing about its credential");
  assert.ok(!reveal.includes(kept[0].password), "the generated password reaches the log");
  assert.ok(reveal.includes(DEFAULT_TESTNET_BOOTSTRAP_EMAIL));
  assert.ok(reveal.includes("/home/node/fiatless-first-boot-credential.txt"));
});

test("a minted credential that cannot be kept creates no account, and the refusal names the way out", async () => {
  const fixture = usersFixture(0);
  await assert.rejects(
    bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      mode: "testnet",
      async hashPassword(password) {
        return `hashed:${password}`;
      },
      generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
      keepPassword: async () => {
        throw new Error("EACCES: permission denied");
      },
    }),
    /Could not keep the generated first-boot credential \(EACCES: permission denied\); set ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
  );
  assert.equal(fixture.records.length, 0);

  // Nowhere to keep it, nothing minted: a log is not a place.
  await assert.rejects(
    bootstrapAdminUser({
      users: fixture.users,
      environment: {},
      mode: "testnet",
      async hashPassword() {
        return "unused";
      },
      generatePassword: () => generateBootstrapPassword((size) => randomBytes(size)),
    }),
    /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
  );
  assert.equal(fixture.records.length, 0);
});

test("the credential file is its owner's alone, and a leftover file or link is replaced, never written through", async (t) => {
  const dir = await mkdtemp(path.join(tmpdir(), "first-boot-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const file = path.join(dir, FIRST_BOOT_CREDENTIAL_FILE);
  const elsewhere = path.join(dir, "elsewhere.txt");
  await writeFile(elsewhere, "untouched\n");
  await symlink(elsewhere, file);

  assert.equal(await writeCredentialFile(file, "admin@fiatless.local", "0123abcd"), file);
  assert.equal(await readFile(file, "utf8"), "email:    admin@fiatless.local\npassword: 0123abcd\n");
  assert.equal((await lstat(file)).isSymbolicLink(), false);
  assert.equal((await stat(file)).mode & 0o777, 0o600);
  assert.equal(await readFile(elsewhere, "utf8"), "untouched\n");

  await writeCredentialFile(file, "admin@fiatless.local", "ffff0000");
  assert.equal(await readFile(file, "utf8"), "email:    admin@fiatless.local\npassword: ffff0000\n");
});

test("mainnet never mints its own administrator credential", async () => {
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
      keepPassword: keeper().keepPassword,
    }),
    /requires explicit ADMINFORTH_BOOTSTRAP_EMAIL and ADMINFORTH_BOOTSTRAP_PASSWORD/,
  );
  assert.equal(fixture.records.length, 0);
});

test("an operator-supplied credential is never echoed to the logs, nor kept anywhere", async () => {
  const fixture = usersFixture(0);
  const { kept, keepPassword } = keeper();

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
    keepPassword,
  });

  assert.deepEqual(result, { status: "created", email: "owner@example.com" });
  assert.equal(describeGeneratedCredential(result), null);
  assert.deepEqual(kept, []);
});

test("every generated credential satisfies the strength rules it must pass", async () => {
  // Iterated to prove the property for real randomness, not for one hand-picked sample.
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
      keepPassword: keeper().keepPassword,
    });
    assert.equal(result.status, "created");
    assert.equal(fixture.records.length, 1);
  }
});
