import assert from "node:assert/strict";
import test from "node:test";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";

// One palette: a raw Tailwind colour class in custom/*.vue is a second palette.

const HERE = new URL(".", import.meta.url).pathname;
const VUE_FILES = readdirSync(HERE).filter((name) => name.endsWith(".vue"));

const RAW_PALETTE =
  /\b(?:[a-z-]+:)*(?:bg|text|border|divide|ring|fill|stroke|accent|outline|shadow|decoration)-(?:gray|slate|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose)-\d{2,3}\b/g;

test("no custom component reaches past the console palette", () => {
  const offenders: string[] = [];
  for (const name of VUE_FILES) {
    const source = readFileSync(join(HERE, name), "utf8");
    for (const hit of source.match(RAW_PALETTE) ?? []) {
      offenders.push(`${name}: ${hit}`);
    }
  }
  assert.deepEqual(offenders, []);
});

test("nothing hides with invisible: the box still scrolls its overflow container", () => {
  // A resting InfoTip gave the Home table a horizontal scrollbar and the Assets panel a vertical one.
  const offenders = VUE_FILES.filter((name) => /\binvisible\b/.test(readFileSync(join(HERE, name), "utf8")));
  assert.deepEqual(offenders, []);
  assert.match(readFileSync(join(HERE, "InfoTip.vue"), "utf8"), /\bhidden\b[^"]*group-hover:block[^"]*peer-focus-visible:block/);
});

test("no custom component carries a dark: variant", () => {
  // singleTheme is dark, so a dark: variant is redundant or pairs with a light class that never paints.
  const offenders: string[] = [];
  for (const name of VUE_FILES) {
    const source = readFileSync(join(HERE, name), "utf8");
    for (const hit of source.match(/\bdark:[a-z0-9:/[\]-]+/g) ?? []) {
      offenders.push(`${name}: ${hit}`);
    }
  }
  assert.deepEqual(offenders, []);
});

test("this test can actually see the files it is guarding", () => {
  // Anti-vacuity: an empty directory would pass both tests above.
  assert.ok(VUE_FILES.length > 15, `only found ${VUE_FILES.length} components`);
  assert.ok(VUE_FILES.includes("Overview.vue"));
  assert.ok("text-gray-500 dark:text-gray-400".match(RAW_PALETTE)?.length === 2);
});
