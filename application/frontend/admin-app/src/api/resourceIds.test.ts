import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

// AdminForth resolves resource ids at runtime and throws on an unknown one; tsc cannot check a string.
// Reads the sources instead of booting AdminForth, whose index.ts needs a database.
function consoleSources(): Array<{ path: string; text: string }> {
  const out: Array<{ path: string; text: string }> = [];
  const root = new URL("../../", import.meta.url);
  for (const dir of ["src/", "custom/"]) {
    const at = new URL(dir, root);
    for (const name of readdirSync(at, { recursive: true, encoding: "utf8" })) {
      if (!/\.(ts|vue)$/.test(name) || name.endsWith(".test.ts") || name.startsWith("standin/")) continue;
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
    if (!path.startsWith("src/resources/")) continue;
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
    // Console-built deep links too: /resource/<unknown id> is a 404 no other test would notice.
    for (const [, id] of text.matchAll(/\/resource\/([a-z0-9_]+)/g)) {
      if (!registered.has(id)) dangling.push(`${path}: link to /resource/${id}`);
    }
  }

  assert.deepEqual(dangling, [], `resource ids with no registered resource:\n  ${dangling.join("\n  ")}`);
});
