import assert from "node:assert/strict";
import test from "node:test";

import { readAdminRuntimeConfig } from "./runtimeAdmission.js";

const VALID_TESTNET_URL =
  "postgresql://fiatless_admin:secret@database.example/fiatless";
const VALID_MAINNET_URL = `${VALID_TESTNET_URL}?sslmode=verify-full`;
// Comfortably over the length floor, high variety, no placeholder marker.
const STRONG_SECRET = "Zq7Bn2Vk9Wr4Xd6Hy1Pu3Ls8Ct5Mj0Ge7Af2Nb4Kv6R";
const environment = (extra: Record<string, string | undefined>) => ({
  ADMINFORTH_SECRET: STRONG_SECRET,
  ...extra,
});

test("accepts exact testnet and mainnet runtime configurations", () => {
  assert.deepEqual(
    readAdminRuntimeConfig(environment({ MODE: "testnet", DATABASE_URL: VALID_TESTNET_URL })),
    { mode: "testnet", databaseUrl: VALID_TESTNET_URL },
  );
  assert.deepEqual(
    readAdminRuntimeConfig(environment({ MODE: "mainnet", DATABASE_URL: VALID_MAINNET_URL })),
    { mode: "mainnet", databaseUrl: VALID_MAINNET_URL },
  );
});

test("rejects missing or non-exact MODE values", () => {
  for (const mode of [undefined, "", "staging", "MAINNET", " mainnet"] as const) {
    assert.throws(
      () => readAdminRuntimeConfig(environment({ MODE: mode, DATABASE_URL: VALID_MAINNET_URL })),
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
      () => readAdminRuntimeConfig(environment({ MODE: "testnet", DATABASE_URL: databaseUrl })),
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
        readAdminRuntimeConfig(environment({
          MODE: "mainnet",
          DATABASE_URL: `${VALID_TESTNET_URL}${suffix}`,
        })),
      /^Error: DATABASE_URL does not satisfy the AdminForth database identity\/TLS policy\.$/,
    );
  }
});

test("database policy errors never contain the supplied URL or password", () => {
  const password = "do-not-print-this";
  const databaseUrl =
    `postgresql://fiatless_runtime:${password}@database.example/fiatless`;

  assert.throws(
    () => readAdminRuntimeConfig(environment({ MODE: "mainnet", DATABASE_URL: databaseUrl })),
    (error: unknown) => {
      assert.ok(error instanceof Error);
      assert.equal(error.message.includes(databaseUrl), false);
      assert.equal(error.message.includes(password), false);
      return true;
    },
  );
});

test("a weak or placeholder session secret is refused before the console starts", () => {
  const check = (mode: "testnet" | "mainnet", secret: string | undefined) =>
    readAdminRuntimeConfig({
      MODE: mode,
      DATABASE_URL: mode === "mainnet" ? VALID_MAINNET_URL : VALID_TESTNET_URL,
      ADMINFORTH_SECRET: secret,
    });

  for (const secret of [undefined, "", "   ", "short", " " + STRONG_SECRET]) {
    assert.throws(() => check("mainnet", secret), /ADMINFORTH_SECRET/);
    assert.throws(() => check("testnet", secret), /ADMINFORTH_SECRET/);
  }

  // Every placeholder this repository actually ships. AdminForth accepts all of
  // them: it only checks that the variable is non-empty.
  for (const secret of [
    "local-development-secret-change-me",
    "local-development-session-secret-not-for-production",
    "change-me-change-me-change-me-change-me",
    "example-secret-example-secret-example",
    "fiatless-admin-session-secret-value-0",
  ]) {
    assert.throws(() => check("mainnet", secret), /ADMINFORTH_SECRET looks like a placeholder/);
    // Testnet keeps booting: a local stack that refuses to start helps nobody.
    assert.deepEqual(check("testnet", secret), {
      mode: "testnet",
      databaseUrl: VALID_TESTNET_URL,
    });
  }

  // Long but repetitive is not a secret.
  assert.throws(
    () => check("mainnet", "abababababababababababababababababababab"),
    /too little variety/,
  );

  // A 20-character secret is fine on testnet and short for mainnet.
  const mediumSecret = "Zq7Bn2Vk9Wr4Xd6Hy1Pu";
  assert.deepEqual(check("testnet", mediumSecret), {
    mode: "testnet",
    databaseUrl: VALID_TESTNET_URL,
  });
  assert.throws(() => check("mainnet", mediumSecret), /at least 32 characters/);

  // And the strong one is accepted in both.
  assert.deepEqual(check("mainnet", STRONG_SECRET), {
    mode: "mainnet",
    databaseUrl: VALID_MAINNET_URL,
  });
});

test("the session secret is never echoed into an error", () => {
  const secret = "do-not-print-this-secret-value-anywhere-ok";
  assert.throws(
    () =>
      readAdminRuntimeConfig({
        MODE: "mainnet",
        DATABASE_URL: "postgresql://fiatless_runtime:x@database.example/fiatless",
        ADMINFORTH_SECRET: secret,
      }),
    (error: unknown) => {
      assert.ok(error instanceof Error);
      assert.equal(error.message.includes(secret), false);
      return true;
    },
  );
});
