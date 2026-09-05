import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

import { CONSOLE_API_BASE, isWalletId } from "./fiatless.js";

// AdminForth issues its session cookie as
//   Set-Cookie: adminforth_<brand>_jwt=…; Path=/admin; HttpOnly; SameSite=Strict
// (adminforth/dist/auth.js pins Path to config.baseUrl, which is "/admin"
// here). RFC 6265 path matching means the browser does NOT attach that cookie
// to a request for /api/anything, so a console route mounted at the app root
// is behind admin.express.authorize with no token to check: every same-origin
// fetch gets 401 and the screen just stays empty.
//
// That is not hypothetical — /api/blockchains and /api/blockchains/evm/available
// were mounted there and could never have answered a browser. tsc cannot type a
// URL string and no other test boots express, so this scan is the guard for the
// whole class.
function consoleSources(dir: string): Array<{ path: string; text: string }> {
  const at = new URL(`../${dir}`, import.meta.url);
  return readdirSync(at)
    .filter((name) => /\.(ts|vue)$/.test(name) && !name.endsWith(".test.ts"))
    .map((name) => ({ path: dir + name, text: readFileSync(new URL(name, at), "utf8") }));
}

test("the console API prefix sits under the admin base url", () => {
  assert.ok(
    CONSOLE_API_BASE.startsWith("/admin/"),
    `${CONSOLE_API_BASE} is outside the auth cookie's Path=/admin`,
  );
});

test("every express route the console registers is under that prefix", () => {
  const routes: string[] = [];
  const outside: string[] = [];
  for (const { path, text } of consoleSources("api/")) {
    for (const [, quote, route] of text.matchAll(/\bapp\.(?:get|post|put|patch|delete)\(\s*(["'`])([^"'`]+)\1/g)) {
      void quote;
      routes.push(`${path}: ${route}`);
      if (!route.startsWith("${CONSOLE_API_BASE}") && !route.startsWith("/admin/")) {
        outside.push(`${path}: ${route}`);
      }
    }
  }
  // Anti-vacuity: a regex that matched nothing would pass the assertion below.
  assert.ok(routes.length >= 5, `found only ${routes.length} routes: ${routes.join(", ")}`);
  assert.deepEqual(outside, [], `routes the auth cookie cannot reach:\n  ${outside.join("\n  ")}`);
});

test("every absolute path a custom component fetches is under that prefix", () => {
  const fetched: string[] = [];
  const outside: string[] = [];
  for (const { path, text } of consoleSources("custom/")) {
    for (const [, quote, url] of text.matchAll(/\bfetch\(\s*(["'`])(\/[^"'`]*)\1?/g)) {
      void quote;
      fetched.push(`${path}: ${url}`);
      if (!url.startsWith("/admin/")) outside.push(`${path}: ${url}`);
    }
  }
  assert.ok(fetched.length >= 3, `found only ${fetched.length} fetches: ${fetched.join(", ")}`);
  assert.deepEqual(outside, [], `fetches that will 401:\n  ${outside.join("\n  ")}`);
});

test("a wallet id that is not a uuid is refused before it reaches Postgres", () => {
  assert.equal(isWalletId("2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11"), true);
  assert.equal(isWalletId("2F1D9F38-8B5A-4F2E-9A1C-6D0D2C7B4E11"), true);
  for (const attempt of [
    "",
    "not-a-uuid",
    "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e1",
    "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e111",
    "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11 OR 1=1",
    "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11'",
    "2f1d9f38_8b5a_4f2e_9a1c_6d0d2c7b4e11",
    "gggggggg-8b5a-4f2e-9a1c-6d0d2c7b4e11",
    null,
    undefined,
    42,
  ]) {
    assert.equal(isWalletId(attempt), false, `accepted ${JSON.stringify(attempt)}`);
  }
});
