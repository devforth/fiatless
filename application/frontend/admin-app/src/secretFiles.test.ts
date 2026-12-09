import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { devNull, tmpdir } from "node:os";
import path from "node:path";
import test, { type TestContext } from "node:test";

import { readSecretFiles } from "./secretFiles.js";

const directory = (t: TestContext) => {
  const root = mkdtempSync(path.join(tmpdir(), "secret-files-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const dir = path.join(root, "hunter2-dir");
  mkdirSync(dir);
  return dir;
};
const file = (dir: string, name: string, body: string) => {
  const target = path.join(dir, name);
  writeFileSync(target, body, { mode: 0o400 });
  return target;
};

test("each secret setting comes from the file its _FILE twin names", (t) => {
  const dir = directory(t);
  const environment: Record<string, string | undefined> = {
    ADMINFORTH_SECRET_FILE: file(dir, "session", "Zq7Bn2Vk9Wr4Xd6Hy1Pu3Ls8Ct5Mj0Ge7Af2Nb4Kv6R\n"),
    DATABASE_URL_FILE: file(dir, "database", "postgresql://fiatless_admin:pass%20word@db/fiatless\r\n"),
    FIATLESS_API_KEY_FILE: file(dir, "api-key", "service key"),
    ANTHROPIC_API_KEY_FILE: file(dir, "anthropic", "provider-key\n"),
    // Not secret-shaped: no _FILE spelling.
    ADMINFORTH_BOOTSTRAP_EMAIL_FILE: file(dir, "email", "owner@example.com"),
    SSL_CERT_FILE: file(dir, "roots.pem", "-----BEGIN CERTIFICATE-----"),
    MODE: "mainnet",
  };
  readSecretFiles(environment);
  assert.deepEqual(Object.fromEntries(Object.entries(environment).filter(([key]) => !key.endsWith("_FILE"))), {
    ADMINFORTH_SECRET: "Zq7Bn2Vk9Wr4Xd6Hy1Pu3Ls8Ct5Mj0Ge7Af2Nb4Kv6R",
    DATABASE_URL: "postgresql://fiatless_admin:pass%20word@db/fiatless",
    FIATLESS_API_KEY: "service key",
    ANTHROPIC_API_KEY: "provider-key",
    MODE: "mainnet",
  });
  assert.deepEqual(
    Object.keys(environment)
      .filter((key) => key.endsWith("_FILE"))
      .sort(),
    ["ADMINFORTH_BOOTSTRAP_EMAIL_FILE", "SSL_CERT_FILE"],
  );
  // A second pass finds nothing to read twice.
  readSecretFiles(environment);
});

test("a secret file that cannot be used is named, never its path or value", (t) => {
  const dir = directory(t);
  const unreadable = file(dir, "unreadable", "hunter2");
  chmodSync(unreadable, 0);
  // R19B SC-3: reading a FIFO blocks startup for good; a device or a huge file reads without end.
  const fifo = path.join(dir, "fifo");
  execFileSync("mkfifo", [fifo]);
  const cases: [Record<string, string>, RegExp][] = [
    [
      { ADMINFORTH_SECRET: "hunter2", ADMINFORTH_SECRET_FILE: file(dir, "secret", "hunter2") },
      /^ADMINFORTH_SECRET and ADMINFORTH_SECRET_FILE are both set/,
    ],
    [
      { ADMINFORTH_SECRET_FILE: path.join(dir, "absent") },
      /^ADMINFORTH_SECRET_FILE names a file the console cannot read \(ENOENT\)/,
    ],
    [
      { ADMINFORTH_SECRET_FILE: dir },
      /^ADMINFORTH_SECRET_FILE names a directory: mount the file that holds ADMINFORTH_SECRET's value \(a regular file of at most 64 KiB\) at that path, or set ADMINFORTH_SECRET instead/,
    ],
    [{ ADMINFORTH_SECRET_FILE: fifo }, /^ADMINFORTH_SECRET_FILE names a named pipe: mount the file/],
    [{ ADMINFORTH_SECRET_FILE: devNull }, /^ADMINFORTH_SECRET_FILE names a device: mount the file/],
    [
      { ADMINFORTH_SECRET_FILE: file(dir, "large", "A".repeat(64 * 1024 + 1)) },
      /^ADMINFORTH_SECRET_FILE names a file larger than 64 KiB: mount the file/,
    ],
    [{ ADMINFORTH_SECRET_FILE: file(dir, "empty", "\n") }, /^ADMINFORTH_SECRET_FILE names an empty file/],
  ];
  if (process.getuid?.() !== 0) {
    cases.push([
      { ADMINFORTH_SECRET_FILE: unreadable },
      /^ADMINFORTH_SECRET_FILE names a file the console cannot read \(EACCES\)/,
    ]);
  }
  for (const [environment, expected] of cases) {
    assert.throws(
      () => readSecretFiles({ ...environment }),
      (error: unknown) => {
        assert.ok(error instanceof Error);
        assert.match(error.message, expected);
        assert.equal(error.message.includes("hunter2"), false, error.message);
        return true;
      },
    );
  }
  // Exactly 64 KiB is a file it reads.
  const largest = { ADMINFORTH_SECRET_FILE: file(dir, "largest", "A".repeat(64 * 1024)) } as Record<string, string>;
  readSecretFiles(largest);
  assert.equal(largest.ADMINFORTH_SECRET?.length, 64 * 1024);
});
