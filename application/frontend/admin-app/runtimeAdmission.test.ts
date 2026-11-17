import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import { EXAMPLE_SESSION_SECRET, readAdminRuntimeConfig, withoutJit } from "./runtimeAdmission.js";

const VALID_TESTNET_URL =
  "postgresql://fiatless_admin:secret@database.example/fiatless";
const VALID_MAINNET_URL = `${VALID_TESTNET_URL}?sslmode=verify-full`;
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

  // Every placeholder the repository ships; AdminForth itself accepts them all.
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

  assert.throws(
    () => check("mainnet", "abababababababababababababababababababab"),
    /too little variety/,
  );

  const mediumSecret = "Zq7Bn2Vk9Wr4Xd6Hy1Pu";
  assert.deepEqual(check("testnet", mediumSecret), {
    mode: "testnet",
    databaseUrl: VALID_TESTNET_URL,
  });
  assert.throws(() => check("mainnet", mediumSecret), /at least 32 characters/);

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

// .env.local.example is copied by hand; a deployed console must never sign its cookies with the copy.
test("the example file's session secret runs only a development console", () => {
  const check = (mode: "testnet" | "mainnet", nodeEnv: string | undefined) =>
    readAdminRuntimeConfig({
      MODE: mode,
      NODE_ENV: nodeEnv,
      DATABASE_URL: mode === "mainnet" ? VALID_MAINNET_URL : VALID_TESTNET_URL,
      ADMINFORTH_SECRET: EXAMPLE_SESSION_SECRET,
    });
  assert.deepEqual(check("testnet", "development"), { mode: "testnet", databaseUrl: VALID_TESTNET_URL });
  for (const nodeEnv of ["production", undefined, "test"]) {
    assert.throws(() => check("testnet", nodeEnv), /^Error: ADMINFORTH_SECRET is \.env\.local\.example's placeholder/);
  }
  assert.throws(() => check("mainnet", "development"), /^Error: ADMINFORTH_SECRET is \.env\.local\.example's placeholder/);
});

test("a database CA bundle named by sslrootcert must be one readable PEM file", (t) => {
  const dir = mkdtempSync(path.join(tmpdir(), "database-ca-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bundle = path.join(dir, "database-ca.pem");
  writeFileSync(bundle, "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n");
  const notPem = path.join(dir, "not-pem.txt");
  writeFileSync(notPem, "not a certificate\n");
  const check = (mode: "testnet" | "mainnet", query: string) =>
    readAdminRuntimeConfig(environment({
      MODE: mode,
      DATABASE_URL: `postgresql://fiatless_admin:do-not-print-this@database.example/fiatless?${query}`,
    }));

  for (const mode of ["testnet", "mainnet"] as const) {
    assert.equal(check(mode, `sslmode=verify-full&sslrootcert=${encodeURIComponent(bundle)}`).mode, mode);
  }
  for (const [query, expected] of [
    [`sslmode=verify-full&sslrootcert=${encodeURIComponent(path.join(dir, "absent.pem"))}`,
      /^Error: DATABASE_URL's sslrootcert names a file the console cannot read \(ENOENT\)/],
    [`sslmode=verify-full&sslrootcert=${encodeURIComponent(dir)}`,
      /^Error: DATABASE_URL's sslrootcert names a file the console cannot read \(EISDIR\)/],
    [`sslmode=verify-full&sslrootcert=${encodeURIComponent(notPem)}`,
      /^Error: DATABASE_URL's sslrootcert names a file that holds no PEM certificate/],
    // node-postgres would read neither the first of two nor an upper-case one.
    [`sslmode=verify-full&sslrootcert=${encodeURIComponent(notPem)}&sslrootcert=${encodeURIComponent(bundle)}`,
      /^Error: DATABASE_URL must name its database CA bundle once, as a lowercase sslrootcert=<path>\.$/],
    [`sslmode=verify-full&SSLROOTCERT=${encodeURIComponent(bundle)}`,
      /^Error: DATABASE_URL must name its database CA bundle once, as a lowercase sslrootcert=<path>\.$/],
  ] as const) {
    assert.throws(() => check("mainnet", query), (error: unknown) => {
      assert.ok(error instanceof Error);
      assert.match(String(error), expected);
      assert.equal(error.message.includes("do-not-print-this"), false);
      return true;
    });
  }
});

// node-postgres sends options at connection start; a console read on stale statistics spent 1.5 s compiling.
test("every console session asks the server to run without JIT, keeping the URL's own settings", async () => {
  const { admin } = await import("./index.js");
  assert.equal(new URL(admin.config.dataSources[0].url).searchParams.get("options"), "-c jit=off");
  const given = `${VALID_MAINNET_URL}&sslrootcert=%2Frun%2Fca.pem&options=-c%20statement_timeout%3D5s`;
  const sent = new URL(withoutJit(given));
  assert.equal(sent.searchParams.get("options"), "-c statement_timeout=5s -c jit=off");
  assert.deepEqual(
    [sent.username, sent.password, sent.host, sent.pathname, sent.searchParams.get("sslmode"),
      sent.searchParams.get("sslrootcert")],
    ["fiatless_admin", "secret", "database.example", "/fiatless", "verify-full", "/run/ca.pem"],
  );
});
