import assert from "node:assert/strict";
import test from "node:test";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";

/**
 * The console has ONE palette, and this is what keeps it that way.
 *
 * Before the re-colour, custom/*.vue carried 587 raw Tailwind palette classes
 * and the generated views carried none — two vocabularies for the same
 * console, kept in step by eye. That is how `bg-green-100 text-green-800` and
 * `bg-green-900 text-green-100` came to mean the same thing on two screens,
 * and why a panel could look correct in isolation and wrong beside the list it
 * sat under.
 *
 * A raw class is not a style mistake; it is a SECOND palette. This test fails
 * on the second one.
 */

const HERE = new URL(".", import.meta.url).pathname;
const VUE_FILES = readdirSync(HERE).filter((name) => name.endsWith(".vue"));

/** Tailwind's own ramps. Anything from these is off the console's system. */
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

test("no custom component carries a dark: variant", () => {
  // The console is `singleTheme: "dark"`, so a `dark:` variant is either
  // redundant or — worse — paired with a light class that will never paint,
  // which reads in the source as if both appearances were considered.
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
  // A path that resolves to an empty directory passes both tests above
  // silently, and would go on passing for as long as it stayed wrong.
  assert.ok(VUE_FILES.length > 15, `only found ${VUE_FILES.length} components`);
  assert.ok(VUE_FILES.includes("Overview.vue"));
  // And the pattern has to match something a human would recognise as raw.
  assert.ok("text-gray-500 dark:text-gray-400".match(RAW_PALETTE)?.length === 2);
});
