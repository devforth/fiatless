import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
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
    refused("08P01", "unsupported startup parameter: options"),
    cause("08P01", "unsupported startup parameter: options") +
      "a pooler before the database refuses the options parameter the console turns JIT off with: give the role " +
      "JIT off (ALTER ROLE fiatless_admin SET jit = off), then let the pooler ignore the option (PgBouncer: " +
      "ignore_startup_parameters = options), or point DATABASE_URL at PostgreSQL.",
  );
  assert.equal(
    refused("ECONNREFUSED", "connect ECONNREFUSED 127.0.0.1:1"),
    cause("ECONNREFUSED", "connect ECONNREFUSED 127.0.0.1:1") +
      "check DATABASE_URL's host, port and database name, and that the database is up and admits the console.",
  );
});

// AdminForth's own discovery exits on a refused connection naming no setting; the console's check comes first.
test("the console checks its database before AdminForth discovers it", () => {
  const consoleDir = fileURLToPath(new URL("..", import.meta.url));
  const started = spawnSync(path.join(consoleDir, "node_modules", ".bin", "tsx"), ["src/index.ts"], {
    cwd: consoleDir,
    encoding: "utf8",
    timeout: 120_000,
    env: {
      PATH: process.env.PATH,
      HOME: process.env.HOME,
      TMPDIR: process.env.TMPDIR,
      NODE_ENV: "production",
      MODE: "testnet",
      DATABASE_URL: "postgresql://fiatless_admin:do-not-print-this@127.0.0.1:1/fiatless?sslmode=verify-full",
      ADMINFORTH_SECRET: randomBytes(32).toString("hex"),
      FIATLESS_BASE_URL: "http://127.0.0.1:1",
      FIATLESS_API_KEY: "console-service-key",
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

// As a pooler that knows no startup options answers: the console's first connection carries jit=off and is refused.
// On a unix socket, which takes no TLS, so the startup message is the first thing the pooler reads.
test("the console's sessions ask for JIT off at connection start, and a refusal of it is named", async (t) => {
  const startups: string[] = [];
  const pooler = createServer((socket) => {
    socket.once("data", (startup) => {
      startups.push(startup.toString("latin1"));
      const fields = Buffer.from("SFATAL\0C08P01\0Munsupported startup parameter: options\0\0", "latin1");
      const length = Buffer.alloc(4);
      length.writeInt32BE(fields.length + 4);
      socket.end(Buffer.concat([Buffer.from("E"), length, fields]));
    });
  });
  const socketDir = mkdtempSync(path.join(tmpdir(), "pooler-"));
  t.after(() => rmSync(socketDir, { recursive: true, force: true }));
  await new Promise<void>((resolve) => pooler.listen(path.join(socketDir, ".s.PGSQL.5432"), resolve));
  t.after(() => pooler.close());
  const consoleDir = fileURLToPath(new URL("..", import.meta.url));
  const child = spawn(path.join(consoleDir, "node_modules", ".bin", "tsx"), ["src/index.ts"], {
    cwd: consoleDir,
    env: {
      PATH: process.env.PATH,
      HOME: process.env.HOME,
      TMPDIR: process.env.TMPDIR,
      NODE_ENV: "production",
      MODE: "testnet",
      DATABASE_URL: `postgresql://fiatless_admin:do-not-print-this@localhost/fiatless?host=${encodeURIComponent(socketDir)}`,
      ADMINFORTH_SECRET: randomBytes(32).toString("hex"),
      FIATLESS_BASE_URL: "http://127.0.0.1:1",
      FIATLESS_API_KEY: "console-service-key",
    },
  });
  let output = "";
  child.stdout.on("data", (chunk) => (output += chunk));
  child.stderr.on("data", (chunk) => (output += chunk));
  const status = await new Promise<number | null>((resolve) => child.on("close", resolve));
  assert.equal(status, 1, output);
  assert.ok(startups.length > 0 && startups.every((startup) => startup.includes("options\0-c jit=off\0")), output);
  assert.match(
    output,
    /AdminForth startup failed: the console cannot use the database DATABASE_URL names \(08P01: unsupported startup parameter: options\): a pooler before the database refuses the options parameter/,
  );
  assert.equal(output.includes("do-not-print-this"), false, output);
});
