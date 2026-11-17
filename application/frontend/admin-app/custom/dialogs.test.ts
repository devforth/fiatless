import assert from "node:assert/strict";
import { readdir, readFile } from "node:fs/promises";
import test from "node:test";

// AdminForth 4's Dialog footer takes the last button as the main one: rightmost on desktop, on top of the phone sheet.
test("every dialog lists its main action last", async () => {
  const here = new URL("./", import.meta.url);
  let dialogs = 0;
  for (const file of (await readdir(here)).filter((name) => name.endsWith(".vue"))) {
    const source = await readFile(new URL(file, here), "utf8");
    for (const [, name] of source.matchAll(/<Dialog\b[^>]*:buttons="(\w+)"/g)) {
      const body = new RegExp(`const ${name} = computed\\(([\\s\\S]*?)\\n\\]?\\);`).exec(source)?.[1];
      assert.ok(body, `${file}: no ${name} array`);
      const last = body.slice(body.lastIndexOf("label:"));
      assert.doesNotMatch(last, /variant: ["']secondary["']/, `${file}: ${name} ends with a secondary button`);
      dialogs += 1;
    }
  }
  assert.ok(dialogs >= 6, `only ${dialogs} dialogs found`);
});
