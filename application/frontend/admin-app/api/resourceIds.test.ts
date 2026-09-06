import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

// AdminForth addresses resources by STRING id — `admin.resource("tokens")`,
// `foreignResource: { resourceId: "coins" }` — and throws at runtime when the id
// is not registered ("Resource with id '...' not found",
// node_modules/adminforth/dist/index.js). `tsc` cannot type a string, and the
// other console tests only exercise registration, so an id left dangling by a
// removed resource is invisible to every existing check.
//
// That is not hypothetical: removing the `transactions` screen left
// api/sweepingFlow.ts calling admin.resource("transactions") on the sweeping
// session show page, a live throw on a reachable page. This test is the guard
// for the whole class rather than for that one id.
//
// It reads sources instead of booting AdminForth: importing index.ts constructs
// the app and needs a database.
function consoleSources(): Array<{ path: string; text: string }> {
  const out: Array<{ path: string; text: string }> = [];
  const root = new URL("../", import.meta.url);
  for (const dir of ["api/", "resources/", "custom/", ""]) {
    const at = new URL(dir, root);
    for (const name of readdirSync(at)) {
      if (!/\.(ts|vue)$/.test(name) || name.endsWith(".test.ts")) continue;
      out.push({
        path: dir + name,
        text: readFileSync(new URL(name, at), "utf8"),
      });
    }
  }
  return out;
}

test("every string resource id the console dereferences is registered", () => {
  const sources = consoleSources();

  const registered = new Set<string>();
  for (const { path, text } of sources) {
    if (!path.startsWith("resources/")) continue;
    for (const [, id] of text.matchAll(/^\s*resourceId:\s*"([^"]+)"/gm)) {
      registered.add(id);
    }
  }
  // Sanity: the scan found the resource directory, not an empty one.
  assert.ok(registered.size >= 10, `found only ${registered.size} resources`);

  const index = readFileSync(new URL("../index.ts", import.meta.url), "utf8");
  const dangling: string[] = [];
  for (const { path, text } of [...sources, { path: "index.ts", text: index }]) {
    for (const [, id] of text.matchAll(/\.resource\(\s*"([^"]+)"\s*\)/g)) {
      if (!registered.has(id)) dangling.push(`${path}: resource("${id}")`);
    }
    for (const [, id] of text.matchAll(/resourceId:\s*"([^"]+)"/g)) {
      if (!registered.has(id)) dangling.push(`${path}: resourceId "${id}"`);
    }
    // A deep link the console builds itself, e.g. the wallet screen's link to
    // one asset's transactions (custom/consoleUrl.ts). AdminForth's list route
    // is `/resource/:resourceId` (spa/src/router/index.ts); an id no resource
    // claims is a 404 the operator finds, not an exception any test sees.
    for (const [, id] of text.matchAll(/\/resource\/([a-z0-9_]+)/g)) {
      if (!registered.has(id)) dangling.push(`${path}: link to /resource/${id}`);
    }
  }

  assert.deepEqual(
    dangling,
    [],
    `resource ids with no registered resource:\n  ${dangling.join("\n  ")}`,
  );
});
