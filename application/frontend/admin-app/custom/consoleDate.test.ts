// A fixed zone for exact strings; this works only because the formatter reads the zone per call.
process.env.TZ = "UTC";

import assert from "node:assert/strict";
import test from "node:test";

import { formatConsoleDateTime, formatConsoleUtc } from "./consoleDate.js";

const BLOCK_TIME = "2026-03-26T06:27:15+00:00";

test("a block time renders with a spelled month and a year", () => {
  assert.equal(formatConsoleDateTime(BLOCK_TIME), "26 Mar 2026, 06:27");
});

test("the month is never a number", () => {
  const rendered = formatConsoleDateTime(BLOCK_TIME);
  assert.match(rendered, /\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b/);
  assert.doesNotMatch(rendered, /\d+\/\d+/, `${rendered} still spells a date as slashes`);
  // Anti-vacuity: "no slashes" alone would pass a formatter that dropped the month or the year.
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
  assert.equal(formatConsoleDateTime("not a timestamp"), "");
  assert.equal(formatConsoleDateTime("2026-13-45T99:99:99Z"), "");
});

test("an S ledger time is the UTC instant and says so, whatever the viewer's zone", () => {
  process.env.TZ = "America/New_York";
  try {
    assert.equal(formatConsoleUtc(BLOCK_TIME), "26 Mar 2026, 06:27 UTC");
    assert.equal(formatConsoleUtc("2026-11-21T23:50:00-05:00"), "22 Nov 2026, 04:50 UTC");
    for (const empty of [null, undefined, "", "not a timestamp"]) assert.equal(formatConsoleUtc(empty), "", JSON.stringify(empty));
  } finally {
    process.env.TZ = "UTC";
  }
});

test("the instant is rendered in the viewer's zone, matching AdminForth", () => {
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
