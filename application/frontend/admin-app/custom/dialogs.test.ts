import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import test from "node:test";

import { PILLS } from "../src/theme.js";

// One line with upper-case hex, whatever Prettier's layout.
const consoleCss = async () =>
  (await readFile(new URL("./console.css", import.meta.url), "utf8"))
    .replace(/\s+/g, " ")
    .replace(/#[0-9a-f]{6}\b/gi, (hex) => hex.toUpperCase());

test("every dialog is flat, closes on a 44 px square and draws Cancel as the S secondary button", async () => {
  const css = await consoleCss();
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

test("every toast's timer ring is its pill's edge, never its hue at a fraction, and the toast is edged", async () => {
  const css = await consoleCss();
  const toast = await readFile(
    new URL("../node_modules/adminforth/dist/spa/src/components/Toast.vue", import.meta.url),
    "utf8",
  );
  const rings = [...toast.matchAll(/dark:stroke-(dark\w+)\/\d+/g)].map((ring) => ring[1]).sort();
  assert.deepEqual(rings, ["darkDanger", "darkPrimary", "darkSuccess", "darkWarning"]);
  const edges = new Set<string>(Object.values(PILLS).map((pill) => pill.edge));
  for (const ring of rings) {
    const rule = new RegExp(
      `html\\.dark \\.afcl-toast rect\\[class\\*="stroke-${ring}"\\] \\{ stroke: (#[0-9A-F]{6}); \\}`,
    );
    assert.ok(edges.has(rule.exec(css)?.[1] ?? ""), `${ring}: no palette edge`);
  }
  assert.match(css, /html\.dark \.afcl-toast \{ border: 1px solid #2C3742; box-shadow: none; \}/);
});
