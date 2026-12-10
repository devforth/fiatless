import assert from "node:assert/strict";
import test from "node:test";

import { StylesGenerator } from "../node_modules/adminforth/dist/modules/styleGenerator.js";
import { styles } from "../node_modules/adminforth/dist/modules/styles.js";

import {
  CANVAS,
  CHAIN_HUES,
  CONSOLE_COLORS,
  CONSOLE_STYLES,
  CONTRAST_PAIRS,
  OFF_PALETTE,
  PILLS,
  contrastRatio,
  resolveColor,
} from "./theme.js";

// Uses AdminForth's own StylesGenerator: a re-implemented resolver would miss its alias traps.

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
      failures.push(`${pair.fg} on ${pair.bg} is ${ratio.toFixed(2)}:1, below ${pair.floor}:1 — ${pair.why}`);
    }
  }
  assert.deepEqual(failures, []);
});

test("every pair names tokens this console actually overrides or a literal", () => {
  // Otherwise a typo would test the vendor's colour instead of ours.
  for (const pair of CONTRAST_PAIRS) {
    for (const side of [pair.fg, pair.bg]) {
      if (side.startsWith("#")) continue;
      assert.ok(Object.prototype.hasOwnProperty.call(resolved, side), `${side} is not an AdminForth style token`);
    }
  }
});

// The S palette's tokens; a colour outside them and the chain hues needs a line in OFF_PALETTE.
const S_PALETTE = [
  "#0B1015",
  "#0E1318",
  "#151C23",
  "#1C242D",
  "#212B35",
  "#2C3742",
  "#E9EEF4",
  "#9AA7B4",
  "#6BA6FF",
  "#7FB3FF",
  "#5DD6A0",
  "#F2B45C",
  "#FF8A80",
  "#6B7785",
  "#3A2E17",
];

function hexOf(value: string): string {
  const parts = value.match(/[\d.]+/g);
  if (!value.startsWith("rgb") || !parts) return value.toLowerCase();
  const [r, g, b, a = "1"] = parts;
  const byte = (n: number) => Math.round(n).toString(16).padStart(2, "0");
  return `#${byte(+r)}${byte(+g)}${byte(+b)}${Number(a) < 1 ? byte(Number(a) * 255) : ""}`;
}

test("every dark and console colour is an S token, a chain hue or a listed exception", () => {
  const allowed = new Set([...S_PALETTE, ...Object.values(CHAIN_HUES)].map((hex) => hex.toLowerCase()));
  const off: string[] = [];
  for (const [name, value] of Object.entries(resolved)) {
    if (!/^(dark|console|pill|chain)/.test(name) || name.includes("Main")) continue;
    const hex = hexOf(String(value));
    if (!allowed.has(hex) && !Object.hasOwn(OFF_PALETTE, hex)) off.push(`${name} = ${value}`);
  }
  assert.deepEqual(off, []);
  for (const value of Object.values(CANVAS)) assert.ok(S_PALETTE.includes(value), `${value} is no S token`);
  assert.equal(hexOf("rgba(11, 16, 21, 0.72)"), "#0b1015b8");
  assert.equal(hexOf("rgba(28,36,45,1)"), "#1c242d");
});

test("no token resolves to a leftover alias string", () => {
  for (const [name, value] of Object.entries(resolved)) {
    assert.ok(!String(value).includes("alias:"), `${name} did not resolve: ${value}`);
  }
});

test("no token this console sets resolves to a fully transparent colour", () => {
  // AdminForth's darkenRGBA parses a "0.05" alpha as 0, so a darken+opacity alias turns invisible.
  for (const name of Object.keys(CONSOLE_COLORS)) {
    const value = String(resolved[name]);
    const alpha = value.startsWith("rgba") ? Number(value.match(/[\d.]+/g)?.[3] ?? "1") : 1;
    assert.notEqual(alpha, 0, `${name} resolved fully transparent: ${value}`);
  }
});

test("contrastRatio agrees with the WCAG reference values", () => {
  assert.equal(contrastRatio("#000000", "#ffffff").toFixed(2), "21.00");
  assert.equal(contrastRatio("#1a56db", "#1a56db").toFixed(2), "1.00");
  // #767676 on white is WCAG's own 4.5:1 boundary example.
  assert.ok(contrastRatio("#767676", "#ffffff") >= 4.5);
  assert.ok(contrastRatio("#777777", "#ffffff") < 4.5);
});

test("a translucent foreground is composited over its background, not read raw", () => {
  const opaque = contrastRatio("#6BA6FF", "#1f2937");
  const quarter = contrastRatio("rgba(107, 166, 255, 0.25)", "#1f2937");
  assert.ok(quarter < opaque, "alpha was ignored");
});

test("a translucent background with nothing named behind it is refused", () => {
  assert.throws(() => contrastRatio("#E5E7EB", "rgba(130,172,255,0.28)"), /surface behind it/);
  assert.ok(contrastRatio("#E5E7EB", "rgba(130,172,255,0.28)", "#1f2937") > 4.5);
});

test("every pair with a translucent background names what it sits on", () => {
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
  const vendor = styles().colors as Record<string, string>;
  const unknown = Object.keys(CONSOLE_COLORS).filter((name) => !(name in vendor) && !OURS.test(name));
  assert.deepEqual(unknown, []);
});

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
  // A token added in a later AdminForth version arrives unmapped and keeps its vendor grey.
  const vendorGreys = new Set([
    "#111827",
    "#1F2937",
    "#374151",
    "#4B5563",
    "#6B7280",
    "#9CA3AF",
    "#D1D5DB",
    "#E5E7EB",
    "#F3F4F6",
    "#F9FAFB",
    // AdminForth 4's zinc greys.
    "#0D0D0F",
    "#121214",
    "#151517",
    "#18181B",
    "#1A1A1D",
    "#1D1D20",
    "#202024",
    "#27272B",
    "#29292E",
    "#3A3A41",
    "#52525B",
    "#6B6B74",
    "#A1A1AA",
    "#D4D4D8",
    "#F4F4F5",
  ]);
  // And pure white, which an inverse alias resolves to as rgba: the console's lightest ink is primaryText.
  const white = /^(#fff|#ffffff|rgba?\(\s*255\s*,\s*255\s*,\s*255\s*(,\s*1\s*)?\))$/i;
  const left: string[] = [];
  for (const [name, value] of Object.entries(resolved)) {
    // A "Main" token cannot be set at all (see below).
    if (!name.startsWith("dark") || name.includes("Main")) continue;
    if (vendorGreys.has(String(value).toUpperCase()) || white.test(String(value))) left.push(`${name} = ${value}`);
  }
  assert.deepEqual(left, []);
});

test("both appearances are themed, and neither group was dropped", () => {
  const set = Object.keys(CONSOLE_COLORS);
  const dark = set.filter((n) => n.startsWith("dark")).length;
  const light = set.filter((n) => n.startsWith("light")).length;
  const ours = set.filter((n) => OURS.test(n)).length;
  assert.ok(dark > 180, `only ${dark} dark tokens`);
  assert.ok(light > 180, `only ${light} light tokens`);
  assert.equal(dark + light + ours, set.length, "a key belongs to no group");
});

test("one colour, one job: the interactive hue is never a state", () => {
  const interactive = new Set<string>([CANVAS.interactive, CANVAS.interactiveLoud, CANVAS.selected]);
  const state = [CANVAS.settled, CANVAS.attention, CANVAS.failure];
  for (const hue of state) assert.ok(!interactive.has(hue), `${hue} is doing two jobs`);
  for (const surface of [CANVAS.sunken, CANVAS.shell, CANVAS.base, CANVAS.raised, CANVAS.overlay]) {
    for (const text of [CANVAS.primaryText, CANVAS.secondaryText, CANVAS.tertiaryText]) {
      assert.notEqual(surface, text);
    }
  }
});

test("a chain hue is never also a state hue", () => {
  const state = new Set<string>([CANVAS.settled, CANVAS.attention, CANVAS.failure]);
  for (const [chain, hue] of Object.entries(CHAIN_HUES)) {
    assert.ok(!state.has(hue), `${chain} shares a value with a state hue`);
  }
  assert.equal(PILLS.positive.text, CANVAS.settled);
  assert.equal(PILLS.warning.text, CANVAS.attention);
  assert.equal(PILLS.negative.text, CANVAS.failure);
});

test("every pill's word clears the floor on its own fill", () => {
  for (const [name, pill] of Object.entries(PILLS)) {
    const ratio = contrastRatio(pill.text, pill.fill);
    assert.ok(ratio >= 4.5, `${name} pill: ${ratio.toFixed(2)}:1`);
    const edge = contrastRatio(pill.edge, CANVAS.raised);
    assert.ok(edge >= 1.35, `${name} pill edge: ${edge.toFixed(2)}:1 on a raised surface`);
  }
});

// Tailwind's own keys, and every one the vendor's styles define: its toasts, menus and secondary buttons among them.
test("the flatten names every shadow key the vendor SPA actually uses", () => {
  const used = ["DEFAULT", "sm", "md", "lg", "xl", "xs", ...Object.keys(styles().boxShadow as Record<string, string>)];
  assert.ok(used.includes("darkPopover") && used.includes("customLight"), "the vendor's keys were not read");
  for (const key of used) {
    assert.equal((CONSOLE_STYLES.boxShadow as Record<string, string>)[key], "none", key);
  }
});

test("each font stack replaces the vendor's whole, no vendor font left behind", () => {
  const { fontFamily } = new StylesGenerator(CONSOLE_STYLES).mergeStyles() as { fontFamily: Record<string, string[]> };
  assert.deepEqual(fontFamily, CONSOLE_STYLES.fontFamily);
});

test("nothing passed to AdminForth is an array but a font stack, and no key hides a Main", () => {
  const walk = (node: unknown, path: string) => {
    // deepMerge copies an array index by index; only a font stack lands on a vendor array.
    assert.ok(!Array.isArray(node) || path.startsWith("styles.fontFamily."), `${path} is an array`);
    if (node === null || typeof node !== "object") return;
    for (const [key, value] of Object.entries(node)) {
      assert.ok(!key.includes("Main"), `${path}.${key} contains "Main"`);
      walk(value, `${path}.${key}`);
    }
  };
  walk(CONSOLE_STYLES, "styles");
});

test("the Main filter is live, not decorative", () => {
  // Anti-vacuity: the vendor really has a "Main" token, so the filter has something to remove.
  const vendor = styles().colors as Record<string, string>;
  assert.ok(
    "darkDatePickerCalendarMainText" in vendor,
    "the vendor renamed its Main token — re-check whether the filter is still needed",
  );
  assert.ok(!("darkDatePickerCalendarMainText" in CONSOLE_COLORS));
});
