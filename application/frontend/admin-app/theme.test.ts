import assert from "node:assert/strict";
import test from "node:test";

import { StylesGenerator } from "./node_modules/adminforth/dist/modules/styleGenerator.js";
import { styles } from "./node_modules/adminforth/dist/modules/styles.js";

import {
  CANVAS,
  CHAIN_HUES,
  CONSOLE_COLORS,
  CONSOLE_STYLES,
  CONTRAST_PAIRS,
  PILLS,
  contrastRatio,
  resolveColor,
} from "./theme.js";

/**
 * The theme's claims, executed.
 *
 * index.ts used to carry its contrast ratios as end-of-line comments —
 * "12.8:1 on #f9fafb" — beside the values they described. A number in prose is
 * a number nobody re-derives: change the value and the comment still reads
 * true. These tests resolve the tokens through AdminForth's OWN generator and
 * compute the ratios, so a wrong claim fails a test rather than aging quietly.
 *
 * Importing the real StylesGenerator is the point. Alias resolution has two
 * traps that a re-implementation would not reproduce (see the tests below),
 * and a copy of the resolver would drift from it on the next version bump.
 */

/** What the console actually ships, resolved exactly as the bundler resolves it. */
const resolved: Record<string, string> = new StylesGenerator({
  colors: CONSOLE_COLORS,
}).mergeStyles().colors;

test("every contrast claim the theme makes is true", () => {
  const failures: string[] = [];
  for (const pair of CONTRAST_PAIRS) {
    const fg = resolveColor(pair.fg, resolved);
    const bg = resolveColor(pair.bg, resolved);
    const ratio = contrastRatio(fg, bg, pair.over && resolveColor(pair.over, resolved));
    if (ratio < pair.floor) {
      failures.push(
        `${pair.fg} on ${pair.bg} is ${ratio.toFixed(2)}:1, below ${pair.floor}:1 — ${pair.why}`,
      );
    }
  }
  assert.deepEqual(failures, []);
});

test("every pair names tokens this console actually overrides or a literal", () => {
  // A typo in a token name would silently resolve to AdminForth's default and
  // the pair would test the vendor's colour instead of ours, passing for the
  // wrong reason.
  for (const pair of CONTRAST_PAIRS) {
    for (const side of [pair.fg, pair.bg]) {
      if (side.startsWith("#")) continue;
      assert.ok(
        Object.prototype.hasOwnProperty.call(resolved, side),
        `${side} is not an AdminForth style token`,
      );
    }
  }
});

test("no token resolves to a leftover alias string", () => {
  // StylesGenerator.mergeStyles resolves in Object.entries order against the
  // PARTIALLY resolved map, so an alias pointing at a token defined later in
  // styles.js is handed the unresolved string; createRGBA's final `else`
  // returns it verbatim and "alias:darkPrimary opacity:0.28" reaches the CSS.
  // It is not an error anywhere, and the element simply has no colour.
  for (const [name, value] of Object.entries(resolved)) {
    assert.ok(!String(value).includes("alias:"), `${name} did not resolve: ${value}`);
  }
});

test("no token this console sets resolves to a fully transparent colour", () => {
  // darkenRGBA/lightenRGBA read their components with /\d+/g, which on
  // "rgba(26,86,219,0.05)" matches 0 and 05 as separate numbers — so alpha
  // becomes the 0 and the colour disappears. Any `alias:x darken opacity:<1`
  // is invisible, silently.
  for (const name of Object.keys(CONSOLE_COLORS)) {
    const value = String(resolved[name]);
    const alpha = value.startsWith("rgba") ? Number(value.match(/[\d.]+/g)?.[3] ?? "1") : 1;
    assert.notEqual(alpha, 0, `${name} resolved fully transparent: ${value}`);
  }
});

test("contrastRatio agrees with the WCAG reference values", () => {
  // Black on white is exactly 21:1 and a colour on itself is exactly 1:1;
  // without these two the ratio function could be scaled wrongly and every
  // assertion above would pass for the wrong reason.
  assert.equal(contrastRatio("#000000", "#ffffff").toFixed(2), "21.00");
  assert.equal(contrastRatio("#1a56db", "#1a56db").toFixed(2), "1.00");
  // #767676 on white is the canonical 4.5:1 boundary value from WCAG's own
  // examples: a ratio function off by a rounding step misses it.
  assert.ok(contrastRatio("#767676", "#ffffff") >= 4.5);
  assert.ok(contrastRatio("#777777", "#ffffff") < 4.5);
});

test("a translucent foreground is composited over its background, not read raw", () => {
  // The sidebar's active pill is an `opacity:` alias, which is NOT a blend:
  // it emits rgba() and the browser composites it. Reading the rgb triple and
  // ignoring the alpha would report the ratio of a colour that never appears.
  const opaque = contrastRatio("#6BA6FF", "#1f2937");
  const quarter = contrastRatio("rgba(107, 166, 255, 0.25)", "#1f2937");
  assert.ok(quarter < opaque, "alpha was ignored");
});

test("a translucent background with nothing named behind it is refused", () => {
  // The first run of this file read the sidebar's active pill raw and reported
  // 1.82:1 for a pairing that actually measures well above the floor. A ratio
  // that cannot be computed honestly must not compute at all.
  assert.throws(
    () => contrastRatio("#E5E7EB", "rgba(130,172,255,0.28)"),
    /surface behind it/,
  );
  assert.ok(contrastRatio("#E5E7EB", "rgba(130,172,255,0.28)", "#1f2937") > 4.5);
});

test("every pair with a translucent background names what it sits on", () => {
  // `over` is optional in the type because most pairs do not need it; this is
  // what stops it being forgotten on one that does.
  for (const pair of CONTRAST_PAIRS) {
    const bg = resolveColor(pair.bg, resolved);
    const translucent = bg.startsWith("rgba") && Number(bg.match(/[\d.]+/g)?.[3] ?? "1") < 1;
    assert.equal(
      translucent,
      pair.over !== undefined,
      `${pair.bg} is ${translucent ? "translucent and needs" : "opaque and must not have"} an \`over\``,
    );
  }
});

test("every name this console sets is a real AdminForth token", () => {
  // A misspelled key is not an error anywhere: it lands in the config, no
  // Tailwind class is generated for it, and the element it was meant for keeps
  // the vendor's colour. `darkFiltersBackgroung` and `darkDialogBackgorund`
  // are the vendor's own typos and MUST be carried; a correction breaks them.
  const vendor = styles().colors as Record<string, string>;
  const unknown = Object.keys(CONSOLE_COLORS).filter(
    (name) => !(name in vendor) && !OURS.test(name),
  );
  assert.deepEqual(unknown, []);
});

/**
 * The console's own namespace, which is NOT an AdminForth token and must not
 * be: these names exist so `custom/*.vue` can use the same values the
 * generated views get, outside any namespace a version bump could collide
 * with. Written as one pattern so the two tests below cannot disagree about
 * what counts as ours.
 */
const OURS = /^(console|pill|chain)[A-Z]/;

test("the console namespace is additive and collides with nothing", () => {
  const vendor = styles().colors as Record<string, string>;
  const ours = Object.keys(CONSOLE_COLORS).filter((name) => OURS.test(name));
  assert.ok(ours.length > 30, `only ${ours.length} console tokens`);
  for (const name of ours) {
    assert.ok(!(name in vendor), `${name} collides with an AdminForth token`);
  }
});

test("no dark token is left holding a vendor grey", () => {
  // The derivation is keyed on the vendor's own values, so a token AdminForth
  // adds in a later version arrives unmapped and keeps its Tailwind grey — one
  // slate-coloured panel in a console that is otherwise this palette. That is
  // exactly the failure nobody reports, so it fails here instead.
  const vendorGreys = new Set([
    "#111827", "#1F2937", "#374151", "#4B5563", "#6B7280",
    "#9CA3AF", "#D1D5DB", "#E5E7EB", "#F3F4F6", "#F9FAFB",
  ]);
  const left: string[] = [];
  for (const [name, value] of Object.entries(resolved)) {
    if (!name.startsWith("dark")) continue;
    if (vendorGreys.has(String(value).toUpperCase())) left.push(`${name} = ${value}`);
  }
  assert.deepEqual(left, []);
});

test("both appearances are themed, and neither group was dropped", () => {
  // DARK_TOKENS and LIGHT_TOKENS are keyed by COLOUR. Spreading them into one
  // object would silently drop an entire group the day the two palettes share
  // a value, and the console would half-revert with nothing to show for it.
  const set = Object.keys(CONSOLE_COLORS);
  const dark = set.filter((n) => n.startsWith("dark")).length;
  const light = set.filter((n) => n.startsWith("light")).length;
  const ours = set.filter((n) => OURS.test(n)).length;
  assert.ok(dark > 180, `only ${dark} dark tokens`);
  assert.ok(light > 180, `only ${light} light tokens`);
  assert.equal(dark + light + ours, set.length, "a key belongs to no group");
});

test("one colour, one job: the interactive hue is never a state", () => {
  // The canvas leads with this rule and it is the one a re-colour breaks
  // first. A blue that also means "settled" makes every link look like a
  // status, and the console's whole job is telling those apart.
  const interactive = new Set<string>([CANVAS.interactive, CANVAS.interactiveLoud, CANVAS.selected]);
  const state = [CANVAS.settled, CANVAS.attention, CANVAS.failure];
  for (const hue of state) assert.ok(!interactive.has(hue), `${hue} is doing two jobs`);
  // And the shell is never a content colour: a surface that equals a text
  // colour is a panel that disappears into its own label.
  for (const surface of [CANVAS.sunken, CANVAS.shell, CANVAS.base, CANVAS.raised, CANVAS.overlay]) {
    for (const text of [CANVAS.primaryText, CANVAS.secondaryText, CANVAS.tertiaryText]) {
      assert.notEqual(surface, text);
    }
  }
});

test("a chain hue is never also a state hue", () => {
  // Solana's #19E3A0 sits one step from "settled" #5DD6A0 and Tron's #FF5C5C
  // one step from "failure" #FF8A80. Spending one value on both jobs is what
  // makes a Tron chip read as an error, which is the single failure the
  // canvas's Rule callout exists to prevent — so it fails here instead of on
  // an operator's screen.
  const state = new Set<string>([CANVAS.settled, CANVAS.attention, CANVAS.failure]);
  for (const [chain, hue] of Object.entries(CHAIN_HUES)) {
    assert.ok(!state.has(hue), `${chain} shares a value with a state hue`);
  }
  // And the pill text colours ARE the state hues: a pill that drifted onto its
  // own value would be a fifth vocabulary nobody declared.
  assert.equal(PILLS.positive.text, CANVAS.settled);
  assert.equal(PILLS.warning.text, CANVAS.attention);
  assert.equal(PILLS.negative.text, CANVAS.failure);
});

test("every pill's word clears the floor on its own fill", () => {
  // A pill is a fill, an edge and a word. The word is the part that carries
  // the meaning — the hue never does that alone — so it is the part that has
  // to be readable, at the 12px the boards draw it.
  for (const [name, pill] of Object.entries(PILLS)) {
    const ratio = contrastRatio(pill.text, pill.fill);
    assert.ok(ratio >= 4.5, `${name} pill: ${ratio.toFixed(2)}:1`);
    // And the edge has to be visible against the surface the pill sits on, or
    // the pill is a floating word.
    const edge = contrastRatio(pill.edge, CANVAS.raised);
    assert.ok(edge >= 1.35, `${name} pill edge: ${edge.toFixed(2)}:1 on a raised surface`);
  }
});

test("the flatten names every shadow key the vendor SPA actually uses", () => {
  // An unnamed key keeps Tailwind's default, so one missed name is one
  // drop-shadow left in a console whose whole elevation model is luminance.
  const used = ["DEFAULT", "sm", "md", "lg", "xl", "xs",
                "listTableShadow", "darkListTableShadow",
                "resourseFormShadow", "darkResourseFormShadow"];
  for (const key of used) {
    assert.equal((CONSOLE_STYLES.boxShadow as Record<string, string>)[key], "none", key);
  }
});

test("nothing passed to AdminForth is an array, and no key hides a Main", () => {
  // Both are silent corruptions in modules/utils.js: deepMerge index-copies an
  // array into {"0":…,"1":…}, and transformObject deletes the substring "Main"
  // from any key and re-files the value under the shortened name.
  const walk = (node: unknown, path: string) => {
    assert.ok(!Array.isArray(node), `${path} is an array`);
    if (node === null || typeof node !== "object") return;
    for (const [key, value] of Object.entries(node)) {
      assert.ok(!key.includes("Main"), `${path}.${key} contains "Main"`);
      walk(value, `${path}.${key}`);
    }
  };
  walk(CONSOLE_STYLES, "styles");
});

test("the Main filter is live, not decorative", () => {
  // The walk above passes trivially if the filter that removes these keys is
  // deleted along with the only key that needs it. This names the one vendor
  // token that trips the trap, so the filter has something to prove.
  const vendor = styles().colors as Record<string, string>;
  assert.ok(
    "darkDatePickerCalendarMainText" in vendor,
    "the vendor renamed its Main token — re-check whether the filter is still needed",
  );
  assert.ok(!("darkDatePickerCalendarMainText" in CONSOLE_COLORS));
});
