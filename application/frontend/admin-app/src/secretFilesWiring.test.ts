import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

// Its own file, so no earlier import has read the environment yet.
test("the console reads each _FILE setting before the start reads the setting", async (t) => {
  const dir = mkdtempSync(path.join(tmpdir(), "secret-files-wiring-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  writeFileSync(path.join(dir, "base-url"), "http://api-from-file.invalid:8080\n");
  writeFileSync(path.join(dir, "api-key"), "key-from-file\n");
  delete process.env.FIATLESS_BASE_URL;
  delete process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_BASE_URL_FILE = path.join(dir, "base-url");
  process.env.FIATLESS_API_KEY_FILE = path.join(dir, "api-key");

  await import("./index.js");
  // The start reads the backend once (runtimeAdmission.ts); the files are settings by then.
  const { readAdminRuntimeConfig } = await import("./runtimeAdmission.js");
  const config = readAdminRuntimeConfig({
    ...process.env,
    MODE: "testnet",
    ADMINFORTH_SECRET: "Zq7Bn2Vk9Wr4Xd6Hy1Pu3Ls8Ct5Mj0Ge7Af2Nb4Kv6R",
    DATABASE_URL: "postgresql://fiatless_admin:secret@database.example/fiatless?sslmode=verify-full",
  });
  assert.deepEqual(config.backend, { url: "http://api-from-file.invalid:8080", key: "key-from-file" });
});
