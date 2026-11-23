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

test("every dialog is flat, closes on a 44 px square and draws Cancel as the S secondary button", async () => {
  const css = await readFile(new URL("./console.css", import.meta.url), "utf8");
  assert.match(css, /html\.dark \.afcl-dialog\[class\],\nhtml\.dark \.afcl-dialog :is\(\.afcl-input, \.afcl-select input, \.afcl-button\)\[class\] \{ box-shadow: none; \}/);
  assert.match(css, /html\.dark \.afcl-dialog-header \.afcl-button\[class\] \{ min-width: 44px; \}/);
  // The vendor's secondary paints its edge and text at 17 % and 80 %; the footer's joins the S secondary and its hover.
  const cancel = 'html\\.dark \\.afcl-dialog-footer \\.afcl-button\\[class~="dark:bg-darkSecondary"\\]';
  assert.match(css, new RegExp(`${cancel} \\{[^}]*border: 1px solid #2C3742;[^}]*background: #1C242D; color: #E9EEF4;`));
  assert.match(css, new RegExp(`${cancel}:hover \\{ background: #2C3742; \\}`));
});
