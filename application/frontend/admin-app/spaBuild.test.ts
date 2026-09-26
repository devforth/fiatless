import assert from "node:assert/strict";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));

test("the SPA builds inside this checkout, not in the tmpdir every checkout on the host shares", async () => {
  const { admin } = await import("./index.js");
  assert.equal(admin.codeInjector.spaTmpPath(), path.join(here, ".adminforth", "spa_tmp"));
});
