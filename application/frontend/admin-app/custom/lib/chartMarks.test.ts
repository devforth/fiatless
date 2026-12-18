import assert from "node:assert/strict";
import test from "node:test";

import {
  dayCounts,
  daySpans,
  dayText,
  dollarChange,
  dollars,
  flowColumns,
  listHref,
  moveCell,
  seriesColumns,
  sparklines,
  tipPlace,
  treasuryColumns,
  type Column,
} from "./chartMarks.js";
import { ledgerFilters, linkedQuery, type LedgerKind } from "./ledgerQuery.js";

const NET = "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb";
const DAY = "2026-12-15";
const BOTH = { sender: true, recipient: true };

// What the list a mark opens filters on: its URL read back as the list reads it.
const listFilters = (kind: LedgerKind, href: string, treasuryWallets?: string[]) => {
  const url = new URL(href, "http://console");
  return ledgerFilters(kind, linkedQuery(kind, Object.fromEntries(url.searchParams), "testnet"), BOTH, 0, {
    treasuryWallets,
  });
};
const day = [
  { field: "event_time", operator: "gte", value: "2026-12-15T00:00:00.000Z" },
  { field: "event_time", operator: "lt", value: "2026-12-16T00:00:00.000Z" },
];

// The predicates internal/schemarules TestEveryChartMarkCountsWhatItsListShows counts each chart's mark by.
test("each chart's mark opens its list on the very rows it counts: the day by the list's own time, and its scope", () => {
  const asset = { chain_asset_id: "a-1" };
  const flowIn = listHref("payments", { from: DAY, to: DAY }, { network: NET, status: "confirmed", scope: asset });
  assert.equal(flowIn, `/resource/payments?network=${NET}&asset_id=a-1&day=${DAY}&status=confirmed`);
  assert.deepEqual(listFilters("payments", flowIn), [
    { field: "state", operator: "eq", value: "confirmed" },
    { field: "blockchain_id", operator: "eq", value: NET },
    ...day,
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
  ]);
  const flowOut = listHref("payouts", { from: DAY, to: DAY }, { network: NET, status: "confirmed", scope: asset });
  assert.deepEqual(listFilters("payouts", flowOut), [
    { field: "status", operator: "eq", value: "confirmed" },
    { field: "blockchain_id", operator: "eq", value: NET },
    ...day.map((filter) => ({ ...filter, field: "created_at" })),
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
  ]);
  const treasury = listHref(
    "transactions",
    { from: DAY, to: DAY },
    { network: NET, scope: { treasury: "1", ...asset } },
  );
  assert.deepEqual(listFilters("transactions", treasury, ["w-t"]), [
    { field: "blockchain_id", operator: "eq", value: NET },
    ...day,
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
    { field: "wallet_id", operator: "in", value: ["w-t"] },
  ]);
  const customer = listHref(
    "payments",
    { from: DAY, to: "2026-12-21" },
    { network: NET, status: "confirmed", scope: { deposit_wallet_id: "d-1", customer: "user_10482", ...asset } },
  );
  assert.deepEqual(listFilters("payments", customer), [
    { field: "state", operator: "eq", value: "confirmed" },
    { field: "blockchain_id", operator: "eq", value: NET },
    day[0],
    { field: "event_time", operator: "lt", value: "2026-12-22T00:00:00.000Z" },
    { field: "deposit_wallet_id", operator: "eq", value: "d-1" },
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
  ]);
});

test("a mark with nothing behind it is no link, and says so", () => {
  const columns = treasuryColumns({
    days: ["2026-12-14", DAY],
    today: DAY,
    shown: ["≈ $16,000", "≈ $16,728"],
    changes: [null, "+$728"],
    carried: [null, "2026-12-14"],
    counts: [0, 9],
    href: (when) => `/list?day=${when}`,
  });
  assert.deepEqual(columns[0].marks[0], {
    label: "Mon 14 Dec 2026: ≈ $16,000, no transactions",
    href: "",
    hint: "No transactions that day",
  });
  assert.deepEqual(columns[1], {
    date: "Tue 15 Dec 2026, so far",
    lines: ["≈ $16,728", "+$728 that day", "Price from 14 Dec"],
    marks: [
      {
        label: "Tue 15 Dec 2026, so far: ≈ $16,728. Open 9 transactions",
        href: `/list?day=${DAY}`,
        hint: "Open 9 transactions",
      },
    ],
  });
});

test("to a viewer who may not open a mark's list it says how many, and is no link", () => {
  const [held] = treasuryColumns({
    days: [DAY],
    today: DAY,
    shown: ["≈ $16,728"],
    changes: [null],
    carried: [null],
    counts: [9],
    href: null,
  });
  assert.deepEqual(held.marks[0], {
    label: "Tue 15 Dec 2026, so far: ≈ $16,728, 9 transactions",
    href: "",
    hint: "9 transactions",
  });
  const [column] = flowColumns({
    days: [DAY],
    today: DAY,
    sides: [{ in: { shown: "≈ $1,850", count: 9, unpriced: 0 }, out: { shown: "≈ $90", count: 1, unpriced: 0 } }],
    hrefs: { in: () => "/payments", out: null },
  });
  assert.deepEqual(
    column.marks.map((mark) => [mark.href, mark.hint, mark.label]),
    [
      ["/payments", "Open 9 payments", "Tue 15 Dec 2026, so far: in ≈ $1,850. Open 9 payments"],
      ["", "1 payout", "Tue 15 Dec 2026, so far: out ≈ $90, 1 payout"],
    ],
  );
});

test("a day of in and out is two marks, each its own list, with what moved without a price", () => {
  const [column] = flowColumns({
    days: [DAY],
    today: "2026-12-17",
    sides: [{ in: { shown: "≈ $1,850", count: 9, unpriced: 2 }, out: { shown: "≈ $0", count: 0, unpriced: 0 } }],
    hrefs: { in: () => "/payments", out: () => "/payouts" },
  });
  assert.deepEqual(column.lines, ["In ≈ $1,850", "+2 payments without a price", "Out ≈ $0"]);
  assert.deepEqual(
    column.marks.map((mark) => [mark.href, mark.hint]),
    [
      ["/payments", "Open 9 payments"],
      ["", "No payouts that day"],
    ],
  );
  assert.equal(column.marks[0].label, "Tue 15 Dec 2026: in ≈ $1,850. Open 9 payments");
  const [week] = seriesColumns({
    spans: [{ from: "2026-12-09", to: DAY, date: "9 Dec – 15 Dec 2026" }],
    shown: ["12 USDT"],
    counts: [1],
    noun: "payment",
    span: "week",
    href: (from, to) => `/payments?from=${from}&to=${to}`,
  });
  assert.deepEqual(week.marks[0], {
    label: "9 Dec – 15 Dec 2026: 12 USDT. Open 1 payment",
    href: `/payments?from=2026-12-09&to=${DAY}`,
    hint: "Open 1 payment",
  });
});

test("arrows walk the days and between in and out, Home and End jump, any other key moves nothing", () => {
  const columns: Column[] = Array.from({ length: 3 }, () => ({
    date: "",
    lines: [],
    marks: [
      { label: "", href: "", hint: "" },
      { label: "", href: "", hint: "" },
    ],
  }));
  assert.deepEqual(moveCell({ column: 2, row: 0 }, "ArrowRight", columns), { column: 2, row: 0 });
  assert.deepEqual(moveCell({ column: 2, row: 0 }, "ArrowLeft", columns), { column: 1, row: 0 });
  assert.deepEqual(moveCell({ column: 1, row: 0 }, "ArrowDown", columns), { column: 1, row: 1 });
  assert.deepEqual(moveCell({ column: 1, row: 1 }, "ArrowDown", columns), { column: 1, row: 1 });
  assert.deepEqual(moveCell({ column: 1, row: 1 }, "ArrowUp", columns), { column: 1, row: 0 });
  assert.deepEqual(moveCell({ column: 1, row: 1 }, "Home", columns), { column: 0, row: 1 });
  assert.deepEqual(moveCell({ column: 0, row: 1 }, "End", columns), { column: 2, row: 1 });
  assert.equal(moveCell({ column: 0, row: 0 }, "Enter", columns), null);
  // One row a day: up and down stay on it.
  const single = columns.map((column) => ({ ...column, marks: column.marks.slice(0, 1) }));
  assert.deepEqual(moveCell({ column: 0, row: 0 }, "ArrowDown", single), { column: 0, row: 0 });
});

test("network lines share one scale as a share of their first day, so one that held still draws flat", () => {
  const lines = sparklines({ tron: [100, 100.6], bsc: [100, 140], xrpl: [100, 70], empty: [0, 5] });
  assert.equal(lines.empty, undefined, "nothing held on the first day: no line");
  // On one scale: Tron's 0.6% stays near the middle while BSC climbs to the top and XRPL falls to the bottom.
  assert.equal(lines.bsc.path, "M25.0 15.6 L75.0 3.0");
  assert.equal(lines.xrpl.path, "M25.0 15.6 L75.0 25.0");
  assert.equal(lines.tron.path, "M25.0 15.6 L75.0 15.4");
  assert.deepEqual(
    [lines.tron.trend, lines.bsc.trend, lines.xrpl.trend],
    ["up 0.6% in 2 days", "up 40% in 2 days", "down 30% in 2 days"],
  );
  assert.equal(sparklines({ flat: [5, 5] }).flat.trend, "no change in 2 days");
});

test("past 30 days the marks are weeks, the newest ending today and the oldest shorter", () => {
  const days = Array.from({ length: 90 }, (_, at) => `d${at}`);
  const weeks = daySpans(days, 7);
  assert.equal(weeks.length, 13);
  assert.deepEqual(weeks[0], { from: 0, to: 5 });
  assert.deepEqual(weeks.at(-1), { from: 83, to: 89 });
  assert.deepEqual(daySpans(days.slice(0, 3), 1), [
    { from: 0, to: 0 },
    { from: 1, to: 1 },
    { from: 2, to: 2 },
  ]);
});

test("the tooltip sits beside its day, flipping left past the middle; numbers read as the console writes them", () => {
  assert.deepEqual(tipPlace(0, 30), { left: "1.67%", shift: "translateX(12px)" });
  assert.deepEqual(tipPlace(29, 30), { left: "98.33%", shift: "translateX(calc(-100% - 12px))" });
  assert.equal(dollars(16728.99), "≈ $16,728");
  assert.equal(dollars(0.4), "< $1");
  assert.equal(dollarChange(-95.4), "−$95");
  assert.equal(dollarChange(1230), "+$1,230");
  assert.deepEqual(
    dayCounts(
      ["2026-12-14", DAY],
      [
        { day: DAY, count: 2 },
        { day: DAY, count: 3 },
        { day: "2026-12-01", count: 9 },
      ],
    ),
    [0, 5],
  );
  assert.equal(dayText(DAY, "2026-12-17"), "Tue 15 Dec 2026");
});
