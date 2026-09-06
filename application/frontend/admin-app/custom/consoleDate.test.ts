// A fixed zone so the assertions below name one exact string. The formatter is
// constructed per call precisely so this works; a formatter cached at import
// time would have frozen the machine's own zone before this line ran.
process.env.TZ = "UTC";

import assert from "node:assert/strict";
import test from "node:test";

import { formatConsoleDateTime } from "./consoleDate.js";

// The owner's own data: every transaction on the stack has this block time.
const BLOCK_TIME = "2026-03-26T06:27:15+00:00";

test("a block time renders with a spelled month and a year", () => {
  assert.equal(formatConsoleDateTime(BLOCK_TIME), "26 Mar 2026, 06:27");
});

test("the month is never a number", () => {
  const rendered = formatConsoleDateTime(BLOCK_TIME);
  // "9/2/2026, 10:42:38 PM" is what this replaced: the defect is a month that
  // reads as a digit, so assert the spelling directly rather than the whole
  // string, which the test above already pins.
  assert.match(rendered, /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/);
  assert.doesNotMatch(rendered, /\d+\/\d+/, `${rendered} still spells a date as slashes`);
  // Anti-vacuity: a formatter that dropped the month entirely would satisfy
  // "no slashes", and one that dropped the year would still read ambiguously.
  assert.ok(rendered.includes("Mar"), `${rendered} lost the month`);
  assert.ok(rendered.includes("2026"), `${rendered} lost the year`);
});

test("every calendar month spells rather than numbers itself", () => {
  const spelled = new Set<string>();
  for (let month = 1; month <= 12; month += 1) {
    const rendered = formatConsoleDateTime(
      `2026-${String(month).padStart(2, "0")}-15T12:00:00+00:00`,
    );
    const name = rendered.split(" ")[1];
    assert.doesNotMatch(name, /^\d+$/, `month ${month} rendered as ${rendered}`);
    spelled.add(name);
  }
  assert.equal(spelled.size, 12, `twelve months collapsed to ${[...spelled].join(",")}`);
});

test("a NULL last_activity_at formats as nothing, not as an Invalid Date", () => {
  for (const empty of [null, undefined, ""]) {
    assert.equal(formatConsoleDateTime(empty), "", `${JSON.stringify(empty)} produced a date`);
  }
  // A malformed timestamp is the same class: the caller hides the field.
  assert.equal(formatConsoleDateTime("not a timestamp"), "");
  assert.equal(formatConsoleDateTime("2026-13-45T99:99:99Z"), "");
});

test("the instant is rendered in the viewer's zone, matching AdminForth", () => {
  // AdminForth's ValueRenderer does dayjs.utc(date).local().format(...), so a
  // panel that pinned UTC would disagree with the list right below it.
  const utc = formatConsoleDateTime(BLOCK_TIME);
  process.env.TZ = "America/New_York";
  try {
    const newYork = formatConsoleDateTime(BLOCK_TIME);
    assert.equal(newYork, "26 Mar 2026, 02:27");
    assert.notEqual(newYork, utc);
  } finally {
    process.env.TZ = "UTC";
  }
});
