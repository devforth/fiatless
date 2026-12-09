import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

test("every dialog is flat, closes on a 44 px square and draws Cancel as the S secondary button", async () => {
  // One line with upper-case hex, whatever Prettier's layout.
  const css = (await readFile(new URL("./console.css", import.meta.url), "utf8"))
    .replace(/\s+/g, " ")
    .replace(/#[0-9a-f]{6}\b/gi, (hex) => hex.toUpperCase());
  assert.match(
    css,
    /html\.dark \.afcl-dialog\[class\], html\.dark \.afcl-dialog :is\(\.afcl-input, \.afcl-select input, \.afcl-button\)\[class\] \{ box-shadow: none; \}/,
  );
  assert.match(css, /html\.dark \.afcl-dialog-header \.afcl-button\[class\] \{ min-width: 44px; \}/);
  // The vendor's secondary paints its edge and text at 17 % and 80 %; the footer's joins the S secondary and its hover.
  const cancel = 'html\\.dark \\.afcl-dialog-footer \\.afcl-button\\[class~="dark:bg-darkSecondary"\\]';
  assert.match(
    css,
    new RegExp(`${cancel} \\{[^}]*border: 1px solid #2C3742;[^}]*background: #1C242D; color: #E9EEF4;`),
  );
  assert.match(css, new RegExp(`${cancel}:hover \\{ background: #2C3742; \\}`));
});
