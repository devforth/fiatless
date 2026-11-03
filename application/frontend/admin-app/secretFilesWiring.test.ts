import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";

// Its own file, so no earlier import has read the environment yet.
test("the console reads each _FILE setting before a module reads the setting", async (t) => {
  const dir = mkdtempSync(path.join(tmpdir(), "secret-files-wiring-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  writeFileSync(path.join(dir, "base-url"), "http://api-from-file.invalid:8080\n");
  writeFileSync(path.join(dir, "api-key"), "key-from-file\n");
  delete process.env.FIATLESS_BASE_URL;
  delete process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_BASE_URL_FILE = path.join(dir, "base-url");
  process.env.FIATLESS_API_KEY_FILE = path.join(dir, "api-key");

  await import("./index.js");
  // api/fiatless.ts fixed its base URL as index.ts loaded it.
  const { callFiatless } = await import("./api/fiatless.js");
  const realFetch = globalThis.fetch;
  let requested = "";
  let authorization: string | null = null;
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    requested = String(input);
    authorization = new Headers(init?.headers).get("Authorization");
    return new Response("{}");
  }) as typeof fetch;
  try {
    await callFiatless("/v1/ping", "GET");
  } finally {
    globalThis.fetch = realFetch;
  }
  assert.equal(requested, "http://api-from-file.invalid:8080/v1/ping");
  assert.equal(authorization, "Bearer key-from-file");
});
