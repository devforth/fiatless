import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

import {
  DATABASE_URL_RULES,
  DEFAULT_DOCS_URL,
  DEFAULT_PUBLIC_ORIGIN,
  EXAMPLE_SESSION_SECRET,
  readAdminRuntimeConfig,
  withoutJit,
} from "./runtimeAdmission.js";

const PLAIN_URL = "postgresql://fiatless_admin:secret@database.example/fiatless";
const VALID_URL = `${PLAIN_URL}?sslmode=verify-full`;
const MODES = ["testnet", "mainnet"] as const;
const STRONG_SECRET = "Zq7Bn2Vk9Wr4Xd6Hy1Pu3Ls8Ct5Mj0Ge7Af2Nb4Kv6R";
const BACKEND = { FIATLESS_BASE_URL: "http://api:8080", FIATLESS_API_KEY: "console-service-key" };
const environment = (extra: Record<string, string | undefined>) => ({
  ADMINFORTH_SECRET: STRONG_SECRET,
  ...BACKEND,
  ...extra,
});
// What every accepted environment above starts the console with besides its database and mode.
const SETTINGS = {
  backend: { url: "http://api:8080", key: "console-service-key" },
  port: 3500,
  docsUrl: DEFAULT_DOCS_URL,
  publicOrigin: DEFAULT_PUBLIC_ORIGIN,
};

test("accepts exact testnet and mainnet runtime configurations", () => {
  for (const mode of MODES) {
    assert.deepEqual(readAdminRuntimeConfig(environment({ MODE: mode, DATABASE_URL: VALID_URL })), {
      mode,
      databaseUrl: VALID_URL,
      ...SETTINGS,
    });
  }
});

test("rejects missing or non-exact MODE values", () => {
  for (const mode of [undefined, "", "staging", "MAINNET", " mainnet"] as const) {
    assert.throws(
      () => readAdminRuntimeConfig(environment({ MODE: mode, DATABASE_URL: VALID_URL })),
      /^Error: MODE must be exactly testnet or mainnet\.$/,
    );
  }
});

test("requires a PostgreSQL URL for the exact admin runtime role, naming the rule it breaks", () => {
  for (const [databaseUrl, rule] of [
    [undefined, "DATABASE_URL is required."],
    ["", "DATABASE_URL is required."],
    ["not-a-url", DATABASE_URL_RULES.url],
    ["postgresql://fiatless_admin:secret@database.example:port/fiatless?sslmode=verify-full", DATABASE_URL_RULES.url],
    ["https://fiatless_admin:secret@database.example/fiatless?sslmode=verify-full", DATABASE_URL_RULES.scheme],
    ["postgresql://fiatless_runtime:secret@database.example/fiatless?sslmode=verify-full", DATABASE_URL_RULES.role],
    [`${VALID_URL}&user=fiatless_admin`, DATABASE_URL_RULES.role],
    [`${VALID_URL}&UsEr=fiatless_admin`, DATABASE_URL_RULES.role],
  ] as const) {
    assert.throws(
      () => readAdminRuntimeConfig(environment({ MODE: "testnet", DATABASE_URL: databaseUrl })),
      (error: unknown) => error instanceof Error && error.message === rule,
      String(databaseUrl),
    );
  }
});

test("every mode requires exactly one lowercase sslmode=verify-full parameter", () => {
  for (const mode of MODES) {
    for (const suffix of [
      "",
      "?sslmode=disable",
      "?sslmode=require",
      "?sslmode=verify-ca",
      "?SSLMODE=verify-full",
      "?sslmode=verify-full&sslmode=verify-full",
      // node-postgres takes the last host, and an upper-case one never.
      "?host=/run/postgresql&host=database.example",
      "?HOST=/run/postgresql",
      "?host=database.example",
    ]) {
      assert.throws(
        () => readAdminRuntimeConfig(environment({ MODE: mode, DATABASE_URL: `${PLAIN_URL}${suffix}` })),
        (error: unknown) => error instanceof Error && error.message === DATABASE_URL_RULES.tls,
        suffix,
      );
    }
  }
});

// The image's own database: node-postgres reaches it through host=<socket directory>, never over the network.
test("a unix socket needs no TLS in either mode", () => {
  for (const mode of MODES) {
    const databaseUrl = `${PLAIN_URL}?host=%2Frun%2Fpostgresql`;
    assert.deepEqual(readAdminRuntimeConfig(environment({ MODE: mode, DATABASE_URL: databaseUrl })), {
      mode,
      databaseUrl,
      ...SETTINGS,
    });
  }
});

test("database policy errors never contain the supplied URL or password", () => {
  const password = "do-not-print-this";
  const databaseUrl = `postgresql://fiatless_runtime:${password}@database.example/fiatless`;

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

// One rule on every network: the secret signs the session cookie wherever the console runs.
test("a weak or placeholder session secret is refused before the console starts", () => {
  for (const mode of MODES) {
    const check = (secret: string | undefined) =>
      readAdminRuntimeConfig({ MODE: mode, DATABASE_URL: VALID_URL, ADMINFORTH_SECRET: secret, ...BACKEND });

    for (const secret of [undefined, "", "   ", "short", " " + STRONG_SECRET]) {
      assert.throws(() => check(secret), /ADMINFORTH_SECRET/);
    }
    // Every placeholder the repository ships; AdminForth itself accepts them all.
    for (const secret of [
      "local-development-secret-change-me",
      "local-development-session-secret-not-for-production",
      "change-me-change-me-change-me-change-me",
      "example-secret-example-secret-example",
      "fiatless-admin-session-secret-value-0",
    ]) {
      assert.throws(() => check(secret), /ADMINFORTH_SECRET looks like a placeholder/);
    }
    assert.throws(() => check("abababababababababababababababababababab"), /too little variety/);
    assert.throws(() => check("Zq7Bn2Vk9Wr4Xd6Hy1Pu"), /^Error: ADMINFORTH_SECRET must be at least 32 characters\.$/);
    assert.deepEqual(check(STRONG_SECRET), { mode, databaseUrl: VALID_URL, ...SETTINGS });
  }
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
// NODE_ENV is how the console was started, not a network: the rule is the same in both modes.
test("the example file's session secret runs only a development console", () => {
  for (const mode of MODES) {
    const check = (nodeEnv: string | undefined) =>
      readAdminRuntimeConfig({
        MODE: mode,
        NODE_ENV: nodeEnv,
        DATABASE_URL: VALID_URL,
        ADMINFORTH_SECRET: EXAMPLE_SESSION_SECRET,
        ...BACKEND,
      });
    assert.deepEqual(check("development"), { mode, databaseUrl: VALID_URL, ...SETTINGS });
    for (const nodeEnv of ["production", undefined, "test"]) {
      assert.throws(() => check(nodeEnv), /^Error: ADMINFORTH_SECRET is \.env\.local\.example's placeholder/);
    }
  }
});

test("a database CA bundle named by sslrootcert must be one readable PEM file", (t) => {
  const dir = mkdtempSync(path.join(tmpdir(), "database-ca-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bundle = path.join(dir, "database-ca.pem");
  writeFileSync(bundle, "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n");
  const notPem = path.join(dir, "not-pem.txt");
  writeFileSync(notPem, "not a certificate\n");
  const check = (mode: "testnet" | "mainnet", query: string) =>
    readAdminRuntimeConfig(
      environment({
        MODE: mode,
        DATABASE_URL: `postgresql://fiatless_admin:do-not-print-this@database.example/fiatless?${query}`,
      }),
    );

  for (const mode of ["testnet", "mainnet"] as const) {
    assert.equal(check(mode, `sslmode=verify-full&sslrootcert=${encodeURIComponent(bundle)}`).mode, mode);
  }
  for (const [query, expected] of [
    [
      `sslmode=verify-full&sslrootcert=${encodeURIComponent(path.join(dir, "absent.pem"))}`,
      /^Error: DATABASE_URL's sslrootcert names a file the console cannot read \(ENOENT\)/,
    ],
    [
      `sslmode=verify-full&sslrootcert=${encodeURIComponent(dir)}`,
      /^Error: DATABASE_URL's sslrootcert names a file the console cannot read \(EISDIR\)/,
    ],
    [
      `sslmode=verify-full&sslrootcert=${encodeURIComponent(notPem)}`,
      /^Error: DATABASE_URL's sslrootcert names a file that holds no PEM certificate/,
    ],
    // node-postgres would read neither the first of two nor an upper-case one.
    [
      `sslmode=verify-full&sslrootcert=${encodeURIComponent(notPem)}&sslrootcert=${encodeURIComponent(bundle)}`,
      /^Error: DATABASE_URL must name its database CA bundle once, as a lowercase sslrootcert=<path>\.$/,
    ],
    [
      `sslmode=verify-full&SSLROOTCERT=${encodeURIComponent(bundle)}`,
      /^Error: DATABASE_URL must name its database CA bundle once, as a lowercase sslrootcert=<path>\.$/,
    ],
  ] as const) {
    assert.throws(
      () => check("mainnet", query),
      (error: unknown) => {
        assert.ok(error instanceof Error);
        assert.match(String(error), expected);
        assert.equal(error.message.includes("do-not-print-this"), false);
        return true;
      },
    );
  }
});

// node-postgres sends options at connection start; a console read on stale statistics spent 1.5 s compiling.
test("every console session asks the server to run without JIT, keeping the URL's own settings", async () => {
  const { admin } = await import("./index.js");
  assert.equal(new URL(admin.config.dataSources[0].url).searchParams.get("options"), "-c jit=off");
  const given = `${VALID_URL}&sslrootcert=%2Frun%2Fca.pem&options=-c%20statement_timeout%3D5s`;
  const sent = new URL(withoutJit(given));
  assert.equal(sent.searchParams.get("options"), "-c statement_timeout=5s -c jit=off");
  assert.deepEqual(
    [
      sent.username,
      sent.password,
      sent.host,
      sent.pathname,
      sent.searchParams.get("sslmode"),
      sent.searchParams.get("sslrootcert"),
    ],
    ["fiatless_admin", "secret", "database.example", "/fiatless", "verify-full", "/run/ca.pem"],
  );
});

// One config, read once; a production console never guesses where the api is or runs without its key.
test("outside development the start refuses a console without the api's URL or its key", () => {
  for (const mode of MODES) {
    for (const nodeEnv of ["production", undefined]) {
      const check = (backend: Record<string, string | undefined>) =>
        readAdminRuntimeConfig({
          MODE: mode,
          NODE_ENV: nodeEnv,
          DATABASE_URL: VALID_URL,
          ADMINFORTH_SECRET: STRONG_SECRET,
          ...backend,
        });
      assert.throws(() => check({ FIATLESS_API_KEY: "k" }), /^Error: FIATLESS_BASE_URL is required/);
      assert.throws(
        () => check({ FIATLESS_BASE_URL: " ", FIATLESS_API_KEY: "k" }),
        /^Error: FIATLESS_BASE_URL is required/,
      );
      assert.throws(() => check({ FIATLESS_BASE_URL: "http://api:8080" }), /^Error: FIATLESS_API_KEY is required/);
      assert.throws(
        () => check({ FIATLESS_BASE_URL: "http://api:8080", FIATLESS_API_KEY: "  " }),
        /^Error: FIATLESS_API_KEY is required/,
      );
      for (const url of ["api:8080", "ftp://api", "http://user:pass@api:8080"]) {
        assert.throws(
          () => check({ FIATLESS_BASE_URL: url, FIATLESS_API_KEY: "k" }),
          /^Error: FIATLESS_BASE_URL must be an http or https URL/,
        );
      }
      assert.deepEqual(check({ FIATLESS_BASE_URL: "https://api.internal:8443/", FIATLESS_API_KEY: "k" }).backend, {
        url: "https://api.internal:8443",
        key: "k",
      });
    }
  }
  // A development console finds the api where go run serves it, and may run without a key (every call answers 503).
  const development = readAdminRuntimeConfig({
    MODE: "testnet",
    NODE_ENV: "development",
    DATABASE_URL: VALID_URL,
    ADMINFORTH_SECRET: STRONG_SECRET,
  });
  assert.deepEqual(development.backend, { url: "http://localhost:8080", key: "" });
});

test("operator links take the docs base the deployment names, an http or https URL, or the default", () => {
  const docs = (value: string | undefined) =>
    readAdminRuntimeConfig(environment({ MODE: "testnet", DATABASE_URL: VALID_URL, CONSOLE_DOCS_URL: value })).docsUrl;
  assert.equal(docs(undefined), DEFAULT_DOCS_URL);
  assert.equal(docs("  "), DEFAULT_DOCS_URL);
  assert.equal(docs("https://docs.example.com/fiatless/v1.0.0/"), "https://docs.example.com/fiatless/v1.0.0");
  for (const bad of ["docs.example.com", "javascript:alert(1)", "https://user:pw@docs.example.com"]) {
    assert.throws(() => docs(bad), /^Error: CONSOLE_DOCS_URL must be an http or https URL/);
  }
});

// The MCP and OAuth URLs are built from it, and OAuth sends codes and tokens there.
test("the public origin is an https origin, or http on this host, and localhost:3500 by default", () => {
  const origin = (value: string | undefined) =>
    readAdminRuntimeConfig(environment({ MODE: "mainnet", DATABASE_URL: VALID_URL, CONSOLE_PUBLIC_ORIGIN: value }))
      .publicOrigin;
  assert.equal(origin(undefined), "http://localhost:3500");
  assert.equal(origin(" "), "http://localhost:3500");
  assert.equal(origin("https://Console.Example.com/"), "https://console.example.com");
  assert.equal(origin("https://console.example.com:8443"), "https://console.example.com:8443");
  for (const loopback of ["http://127.0.0.1:3610", "http://[::1]:3500", "http://localhost"]) {
    assert.equal(origin(loopback), loopback);
  }
  for (const [bad, rule] of [
    ["console.example.com", /must be an origin, such as/],
    ["http://console.example.com", /must be https, or http on localhost/],
    ["http://10.0.0.5:3500", /must be https, or http on localhost/],
    ["ftp://console.example.com", /must be https, or http on localhost/],
    ["https://console.example.com/admin", /an origin alone/],
    ["https://console.example.com/?a=1", /an origin alone/],
    ["https://user:pw@console.example.com", /an origin alone/],
  ] as const) {
    assert.throws(() => origin(bad), rule, bad);
  }
});
