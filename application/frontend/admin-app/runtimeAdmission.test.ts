import assert from "node:assert/strict";
import test from "node:test";

import { readAdminRuntimeConfig } from "./runtimeAdmission.js";

const VALID_TESTNET_URL =
  "postgresql://fiatless_admin:secret@database.example/fiatless";
const VALID_MAINNET_URL = `${VALID_TESTNET_URL}?sslmode=verify-full`;

test("accepts exact testnet and mainnet runtime configurations", () => {
  assert.deepEqual(
    readAdminRuntimeConfig({ MODE: "testnet", DATABASE_URL: VALID_TESTNET_URL }),
    { mode: "testnet", databaseUrl: VALID_TESTNET_URL },
  );
  assert.deepEqual(
    readAdminRuntimeConfig({ MODE: "mainnet", DATABASE_URL: VALID_MAINNET_URL }),
    { mode: "mainnet", databaseUrl: VALID_MAINNET_URL },
  );
});

test("rejects missing or non-exact MODE values", () => {
  for (const mode of [undefined, "", "staging", "MAINNET", " mainnet"] as const) {
    assert.throws(
      () => readAdminRuntimeConfig({ MODE: mode, DATABASE_URL: VALID_MAINNET_URL }),
      /^Error: MODE must be exactly testnet or mainnet\.$/,
    );
  }
});

test("requires a PostgreSQL URL for the exact admin runtime role", () => {
  for (const databaseUrl of [
    undefined,
    "",
    "not-a-url",
    "https://fiatless_admin:secret@database.example/fiatless",
    "postgresql://fiatless_runtime:secret@database.example/fiatless",
    "postgresql://fiatless_admin:secret@database.example/fiatless?user=fiatless_admin",
    "postgresql://fiatless_admin:secret@database.example/fiatless?UsEr=fiatless_admin",
  ] as const) {
    assert.throws(
      () => readAdminRuntimeConfig({ MODE: "testnet", DATABASE_URL: databaseUrl }),
      /DATABASE_URL (?:is required|does not satisfy the AdminForth database identity\/TLS policy)/,
    );
  }
});

test("mainnet requires exactly one lowercase sslmode=verify-full parameter", () => {
  for (const suffix of [
    "",
    "?sslmode=require",
    "?SSLMODE=verify-full",
    "?sslmode=verify-full&sslmode=verify-full",
  ]) {
    assert.throws(
      () =>
        readAdminRuntimeConfig({
          MODE: "mainnet",
          DATABASE_URL: `${VALID_TESTNET_URL}${suffix}`,
        }),
      /^Error: DATABASE_URL does not satisfy the AdminForth database identity\/TLS policy\.$/,
    );
  }
});

test("database policy errors never contain the supplied URL or password", () => {
  const password = "do-not-print-this";
  const databaseUrl =
    `postgresql://fiatless_runtime:${password}@database.example/fiatless`;

  assert.throws(
    () => readAdminRuntimeConfig({ MODE: "mainnet", DATABASE_URL: databaseUrl }),
    (error: unknown) => {
      assert.ok(error instanceof Error);
      assert.equal(error.message.includes(databaseUrl), false);
      assert.equal(error.message.includes(password), false);
      return true;
    },
  );
});
