import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

import { CONSOLE_API_BASE, isWalletId } from "./fiatless.js";
import { CONSOLE_API } from "../../custom/shared/api.js";

// AdminForth's session cookie has Path=/admin, so a route outside it gets no cookie and answers 401 to every fetch.
function consoleSources(dir: string): Array<{ path: string; text: string }> {
  const at = new URL(`../../${dir}`, import.meta.url);
  return readdirSync(at, { recursive: true, encoding: "utf8" })
    .filter((name) => /\.(ts|vue)$/.test(name) && !name.endsWith(".test.ts") && !name.startsWith("standin/"))
    .map((name) => ({ path: dir + name, text: readFileSync(new URL(name, at), "utf8") }));
}

test("the console API prefix sits under the admin base url, for the server and the pages alike", () => {
  assert.ok(CONSOLE_API_BASE.startsWith("/admin/"), `${CONSOLE_API_BASE} is outside the auth cookie's Path=/admin`);
  assert.equal(CONSOLE_API, CONSOLE_API_BASE);
});

// CONSOLE-11: a page reaches a console route only through custom/shared/api.ts, which owns the base, no-store, the
// deadline and the refusal; a fetch of its own would skip all four.
test("no page calls fetch except through the shared client", () => {
  const sources = consoleSources("custom/").filter(({ path }) => path !== "custom/shared/api.ts");
  assert.ok(sources.length > 50, "the custom directory did not load");
  const direct = sources.filter(({ text }) => /\bfetch\(/.test(text)).map(({ path }) => path);
  assert.deepEqual(direct, [], `pages that fetch on their own:\n  ${direct.join("\n  ")}`);
  assert.match(
    readFileSync(new URL("../../custom/shared/api.ts", import.meta.url), "utf8"),
    /await fetch\(`\$\{CONSOLE_API\}\$\{path\}`/,
  );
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
