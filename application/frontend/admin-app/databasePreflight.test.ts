import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { describeDatabaseRefusal } from "./databasePreflight.js";

test("a database refusal names the setting that clears it", () => {
  const refused = (code: string, message: string) =>
    describeDatabaseRefusal(Object.assign(new Error(message), { code }));
  const cause = (code: string, message: string) =>
    `the console cannot use the database DATABASE_URL names (${code}: ${message}): `;
  for (const code of [
    "UNABLE_TO_VERIFY_LEAF_SIGNATURE",
    "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
    "SELF_SIGNED_CERT_IN_CHAIN",
    "DEPTH_ZERO_SELF_SIGNED_CERT",
  ]) {
    assert.equal(
      refused(code, "unable to verify the first certificate"),
      cause(code, "unable to verify the first certificate") +
        "a CA the console does not trust signed the database's certificate: add its CA bundle to DATABASE_URL as " +
        "sslrootcert=<path>.",
    );
  }
  const password = 'password authentication failed for user "fiatless_admin"';
  assert.equal(
    refused("28P01", password),
    cause("28P01", password) + "the database refused fiatless_admin's password: correct it in DATABASE_URL.",
  );
  assert.equal(
    refused("ECONNREFUSED", "connect ECONNREFUSED 127.0.0.1:1"),
    cause("ECONNREFUSED", "connect ECONNREFUSED 127.0.0.1:1") +
      "check DATABASE_URL's host, port and database name, and that the database is up and admits the console.",
  );
});

// AdminForth's own discovery exits on a refused connection naming no setting; the console's check comes first.
test("the console checks its database before AdminForth discovers it", () => {
  const consoleDir = path.dirname(fileURLToPath(import.meta.url));
  const started = spawnSync(path.join(consoleDir, "node_modules", ".bin", "tsx"), ["index.ts"], {
    cwd: consoleDir,
    encoding: "utf8",
    timeout: 120_000,
    env: {
      PATH: process.env.PATH,
      HOME: process.env.HOME,
      TMPDIR: process.env.TMPDIR,
      NODE_ENV: "production",
      MODE: "testnet",
      DATABASE_URL: "postgresql://fiatless_admin:do-not-print-this@127.0.0.1:1/fiatless",
      ADMINFORTH_SECRET: randomBytes(32).toString("hex"),
    },
  });
  const output = `${started.stdout}${started.stderr}`;
  assert.equal(started.status, 1, output);
  assert.match(
    started.stderr,
    /AdminForth startup failed: the console cannot use the database DATABASE_URL names \(ECONNREFUSED: connect ECONNREFUSED 127\.0\.0\.1:1\): check DATABASE_URL's host/,
  );
  assert.equal(output.includes("do-not-print-this"), false, output);
});
