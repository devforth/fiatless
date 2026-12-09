import test from "node:test";
import assert from "node:assert/strict";
import {
  feeSatoshis,
  flowFacts,
  flowFee,
  flowRibbons,
  flowRows,
  formatSatoshis,
  RIBBON_ROW,
  satoshiText,
  totalSatoshis,
  opReturnText,
  showsFlowPanel,
  type BitcoinFlow,
  type BitcoinFlowEntry,
} from "./bitcoinFlow.js";

const entries = (...values: (string | null)[]) => values.map((value_sats, index) => ({ index, value_sats }));

test("Bitcoin amounts, totals, and fees retain every satoshi without floating point", () => {
  assert.equal(totalSatoshis(entries("9007199254740993", "1")), "9007199254740994");
  assert.equal(formatSatoshis("9007199254740993", "BTC"), "90,071,992.54740993");
  assert.equal(formatSatoshis("9007199254740993", "sat"), "9,007,199,254,740,993");
  assert.equal(formatSatoshis("1", "BTC"), "0.00000001");
  assert.equal(formatSatoshis("0", "BTC"), "0.00000000");
  assert.equal(feeSatoshis(entries("50000", "50000"), entries("99612", "0")), "388");
});

test("missing prevouts, malformed amounts, and coinbase never imply zero input or fee", () => {
  assert.equal(totalSatoshis(entries("1000", null)), null);
  assert.equal(totalSatoshis([]), null);
  assert.equal(feeSatoshis(entries(null), entries("1000")), null);
  assert.equal(feeSatoshis([{ index: 0, value_sats: null, coinbase: true }], entries("625000000")), null);
  assert.equal(feeSatoshis(entries("1"), entries("2")), null);
  for (const value of ["-1", "1e8", "1.5", "NaN"]) assert.equal(formatSatoshis(value, "BTC"), "Unavailable");
});

test("OP_RETURN displays valid pushed text, leaving binary and malformed scripts as hex", () => {
  assert.equal(opReturnText("6a0548656c6c6f"), "Hello");
  assert.equal(opReturnText("6a4c0548656c6c6f"), "Hello");
  assert.equal(opReturnText("6a4d050048656c6c6f"), "Hello");
  assert.equal(opReturnText("6a4e0500000048656c6c6f"), "Hello");
  assert.equal(opReturnText("6a0248690320e282"), null, "invalid UTF-8 must not be invented as replacement text");
  assert.equal(opReturnText("6a02486902c2a3"), "Hi £");
  for (const hex of ["6a", "6a6", "6a4d01", "6a05ff", "6a0100", "6a51", "5120", "6a01ff"])
    assert.equal(opReturnText(hex), null);
});

test("an S amount drops trailing zeros in BTC and groups satoshis, never through a float", () => {
  assert.equal(satoshiText("120000", "BTC"), "0.0012 BTC");
  assert.equal(satoshiText("100000000", "BTC"), "1 BTC");
  assert.equal(satoshiText("10000000000", "BTC"), "100 BTC");
  assert.equal(satoshiText("0", "BTC"), "0 BTC");
  assert.equal(satoshiText("9007199254740993", "BTC"), "90,071,992.54740993 BTC");
  assert.equal(satoshiText("589141", "sat"), "589,141 sat");
  assert.equal(satoshiText(null, "BTC"), "Unavailable");
});

const flow = (patch: Partial<BitcoinFlow>): BitcoinFlow => ({
  supported: true,
  status: "available",
  inputs_visible: true,
  outputs_visible: true,
  inputs: [{ index: 0, value_sats: "589141", address: "tb1pjhaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04ha" }],
  outputs: [
    { index: 0, value_sats: "120000", address: "tb1p3zaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaayhpq" },
    { index: 1, value_sats: "469000", address: "tb1pchaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaxxxx" },
  ],
  ...patch,
});

test("a payment drawer lists each input and output beside its address, then the fee the two leave", () => {
  assert.deepEqual(flowFacts(flow({})), [
    { label: "Input", value: "0.00589141 BTC", note: "tb1pjh…04ha" },
    { label: "Output", value: "0.0012 BTC", note: "tb1p3z…yhpq" },
    { label: "Output", value: "0.00469 BTC", note: "tb1pch…xxxx" },
    { label: "Network fee", value: "0.00000141 BTC", note: "", muted: false },
  ]);
  // Without a side's key that side and the fee it would reveal read Withheld; a long side says how many more it holds.
  assert.deepEqual(
    flowFacts(flow({ inputs_visible: false, outputs_visible: false, inputs: [], outputs: [] })).map((row) => [
      row.label,
      row.value,
    ]),
    [
      ["Inputs", "Withheld"],
      ["Outputs", "Withheld"],
      ["Network fee", "Withheld"],
    ],
  );
  const many = flowFacts(
    flow({ outputs: Array.from({ length: 9 }, (_, index) => ({ index, value_sats: "1", script_type: "nulldata" })) }),
    6,
  );
  assert.deepEqual(
    many.slice(1, 3).map((row) => [row.label, row.note]),
    [
      ["Output", "Data"],
      ["Output", "Data"],
    ],
  );
  assert.deepEqual(many.at(-2), { label: "Outputs", value: "3 more", note: "", muted: true });
  assert.equal(flowFacts(flow({ inputs: [{ index: 0, value_sats: null, coinbase: true }] }))[0].value, "Coinbase");
  assert.equal(flowFacts(flow({ inputs: [{ index: 0, value_sats: null, coinbase: true }] })).at(-1)?.value, "None");
  assert.deepEqual(flowFacts(flow({ status: "unavailable" })), [
    { label: "Inputs and outputs", value: "Unavailable", note: "", muted: true },
  ]);
});

test("a transaction page shows the fee the two sides leave only to a viewer of both, and the recorded one without an answer", () => {
  const both = { from: true, to: true };
  assert.equal(flowFee(flow({}), both, "BTC"), "0.00000141 BTC");
  assert.equal(flowFee(flow({}), both, "sat"), "141 sat");
  for (const [patch, keys] of [
    [{ inputs_visible: false }, both],
    [{ outputs_visible: false }, both],
    [{}, { from: false, to: true }],
    [{}, { from: true, to: false }],
  ] as const) {
    assert.equal(flowFee(flow(patch), keys, "BTC"), "Withheld", JSON.stringify([patch, keys]));
  }
  assert.equal(flowFee(null, both, "BTC"), null);
  assert.equal(flowFee(flow({ status: "unavailable" }), both, "BTC"), null);
  assert.equal(
    flowFee(flow({ inputs: [{ index: 0, value_sats: null }] }), both, "BTC"),
    null,
    "an unknown input value leaves the recorded fee",
  );
});

test("the panel is absent where evidence can never exist, and waits for the answer only on Bitcoin", () => {
  assert.equal(showsFlowPanel({ supported: true, retryable: false }, false, true), false, "a final answer stays final");
  assert.equal(showsFlowPanel({ supported: false, retryable: false }, false, true), false);
  assert.equal(
    showsFlowPanel({ supported: true }, false, false),
    true,
    "a node that answered unavailable can be retried",
  );
  assert.equal(showsFlowPanel({ supported: true, retryable: true }, false, false), true);
  assert.equal(showsFlowPanel(null, true, true), true);
  assert.equal(showsFlowPanel(null, true, false), false, "another chain shows nothing while it loads");
  assert.equal(showsFlowPanel(null, false, true), false);
});

const OURS = "tb1qoursaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaours";
const isOurs = (entry: BitcoinFlowEntry) => entry.address === OURS;
const all = (entries: BitcoinFlowEntry[]) => flowRows(entries, 6, true, isOurs);
const drawn = (inputs: BitcoinFlowEntry[], outputs: BitcoinFlowEntry[], open = false) =>
  flowRibbons(
    flowRows(inputs, 6, open, isOurs),
    flowRows(outputs, 6, open, isOurs),
    isOurs,
    feeSatoshis(inputs, outputs),
  );
const near = (actual: number, expected: number) =>
  assert.ok(Math.abs(actual - expected) < 0.01, `${actual} is not ${expected}`);
// A band's centre line: where it leaves its row (x 0 or 100) and where it meets the hub (x 50).
const ends = (d: string) =>
  d
    .match(/^M(?:0|100) ([\d.]+)C\d+ [\d.]+ \d+ [\d.]+ 50 ([\d.]+)$/)!
    .slice(1)
    .map(Number);

test('a long side shows cap - 1 rows, ours kept, and one "+N more" row with the rest\'s sum and how many are ours', () => {
  const forty = entries(...Array.from({ length: 40 }, (_, index) => String(1000 + index)));
  assert.deepEqual(
    flowRows(forty.slice(0, 6), 6, false, isOurs),
    { shown: forty.slice(0, 6), rest: null },
    "up to the cap, every row",
  );
  const capped = flowRows(forty, 6, false, isOurs);
  assert.deepEqual(
    capped.shown.map((entry) => entry.index),
    [0, 1, 2, 3, 4],
  );
  assert.deepEqual(capped.rest, {
    count: 35,
    sats: String(Array.from({ length: 35 }, (_, index) => 1005 + index).reduce((a, b) => a + b)),
    ours: 0,
  });
  const mixed = forty.map((entry) => (entry.index === 20 ? { ...entry, address: OURS } : entry));
  assert.deepEqual(
    flowRows(mixed, 6, false, isOurs).shown.map((entry) => entry.index),
    [0, 1, 2, 3, 20],
    "ours is never folded away",
  );
  assert.equal(flowRows(mixed, 6, false, isOurs).rest?.sats, String(Number(capped.rest?.sats) + 1004 - 1020));
  // More of ours than the rows hold (a payout spending many coins of its wallet): the rest says how many it folds.
  const many = flowRows(
    forty.map((entry) => (entry.index % 4 === 0 ? { ...entry, address: OURS } : entry)),
    6,
    false,
    isOurs,
  );
  assert.deepEqual(
    many.shown.map((entry) => entry.index),
    [0, 4, 8, 12, 16],
  );
  assert.deepEqual([many.rest?.count, many.rest?.ours], [35, 5]);
  assert.deepEqual(all(forty), { shown: forty, rest: null }, "an open side shows every row");
  assert.equal(
    flowRows(entries(...Array.from({ length: 9 }, () => "1"), null), 6, false, isOurs).rest?.sats,
    null,
    "an unknown value leaves the sum unknown",
  );
});

test("each band runs from its row's middle to its share of the hub, as thick as its value on one scale, the fee under the hub", () => {
  // 1 input -> our 0.0012 BTC and the sender's change, 141 sat of fee.
  const drawing = drawn(
    [{ index: 0, value_sats: "589141" }],
    [
      { index: 0, value_sats: "120000", address: OURS },
      { index: 1, value_sats: "469000" },
    ],
  )!;
  assert.deepEqual(
    drawing.ribbons.map((ribbon) => ribbon.tone),
    ["other", "ours", "other"],
  );
  const [input, ours, change] = drawing.ribbons.map((ribbon) => ribbon.width);
  near(input, 32);
  near(ours, (120000 / 589141) * 32);
  near(change, (469000 / 589141) * 32);
  assert.deepEqual(drawing.hub, [16, 48]);
  assert.deepEqual(ends(drawing.ribbons[0].d), [RIBBON_ROW / 2, 32]);
  near(ends(drawing.ribbons[1].d)[1], 16 + ours / 2);
  assert.equal(ends(drawing.ribbons[2].d)[0], RIBBON_ROW + RIBBON_ROW / 2);
  near(ends(drawing.ribbons[2].d)[1], 16 + ours + change / 2);
  assert.equal(drawing.fee, 48, "the fee hangs from the hub, below what the outputs take");
  assert.ok(
    drawing.height >= 2 * RIBBON_ROW && drawing.fee + 40 <= drawing.height,
    "the fee and its label stay inside",
  );

  // 3 inputs -> 1 output: the hub between the sides, every input in proportion.
  const merge = drawn(entries("50000", "30000", "20000"), entries("99000"))!;
  assert.deepEqual(
    merge.ribbons.map((ribbon) => Math.round(ribbon.width * 100) / 100),
    [16, 9.6, 6.4, 31.68],
  );
  assert.deepEqual(merge.hub, [28, 60]);
  assert.equal(merge.height, 3 * RIBBON_ROW);
  assert.equal(drawn(entries("1000"), entries("1000"))?.fee, null, "no fee, nothing hangs");
});

test("the hub keeps true shares, so the part of it no output takes is the fee, however thick the thin bands are drawn", () => {
  // 25 inputs from 0.00005 BTC, five shown and "+20 more"; 0.00001 of their 0.00185 BTC is fee.
  const drawing = drawn(entries(...Array.from({ length: 25 }, (_, index) => String(5000 + index * 200))), [
    { index: 0, value_sats: "120000", address: OURS },
    { index: 1, value_sats: "64000" },
  ])!;
  const [top, bottom] = drawing.hub;
  const span = bottom - top;
  const rest = drawing.ribbons[5],
    change = drawing.ribbons[7];
  near(ends(rest.d)[1] + rest.width / 2, bottom);
  near(span - (ends(change.d)[1] + change.width / 2 - top), span * (1000 / 185000));
  // A thin input is drawn THIN thick, centred on its true share.
  assert.equal(drawing.ribbons[0].width, 2);
  near(ends(drawing.ribbons[0].d)[1], top + ((5000 / 185000) * 32) / 2);
});

test('a "+N more" band is ours only when every row it folds is ours', () => {
  // A deposit address's 25 coins swept in one transaction.
  const sweep = Array.from({ length: 25 }, (_, index) => ({ index, value_sats: "40000", address: OURS }));
  assert.deepEqual(
    drawn(sweep, entries("999000"))!.ribbons.map((ribbon) => ribbon.tone),
    [...Array(6).fill("ours"), "other"],
  );
  const mixed = sweep.map((entry) => (entry.index === 24 ? { ...entry, address: "tb1qsomeoneelse" } : entry));
  assert.deepEqual(
    drawn(mixed, entries("999000"))!.ribbons.map((ribbon) => ribbon.tone),
    [...Array(5).fill("ours"), "other", "other"],
  );
});

test('many inputs draw five and one "+N more" band, and a side of more than twelve rows is not drawn', () => {
  const inputs = entries(...Array.from({ length: 25 }, () => "4000"));
  const drawing = drawn(inputs, [
    { index: 0, value_sats: "60000", address: OURS },
    { index: 1, value_sats: "39000" },
  ])!;
  assert.equal(drawing.ribbons.length, 6 + 2);
  near(drawing.ribbons[5].width, ((20 * 4000) / 100000) * 32);
  assert.equal(drawing.height, 6 * RIBBON_ROW);
  assert.ok(drawing.hub[0] >= 0 && drawing.hub[1] + 40 <= drawing.height);
  // Open, one band a row up to twelve; past that the bands would run near-vertical to a far hub, and the lists say it alone.
  const twelve = drawn(inputs.slice(0, 12), entries("47000"), true)!;
  assert.equal(twelve.height, 12 * RIBBON_ROW);
  assert.equal(ends(twelve.ribbons[11].d)[0], 11 * RIBBON_ROW + RIBBON_ROW / 2);
  assert.equal(drawn(inputs.slice(0, 13), entries("51000"), true), null);
  assert.equal(drawn(inputs, entries("99000"), true), null);
});

test("an unknown amount is a ghost band of no scale, and a zero output a hairline", () => {
  const unknown = drawn(entries(null, "50000"), entries("99612"))!;
  assert.deepEqual(
    unknown.ribbons.map((ribbon) => [ribbon.tone, Math.round(ribbon.width * 100) / 100]),
    [
      ["unknown", 8],
      ["other", 16.06],
      ["other", 32],
    ],
  );
  assert.equal(unknown.fee, null, "without every input the fee is unknown");
  const coinbase = drawn([{ index: 0, value_sats: null, coinbase: true }], entries("312500000"))!;
  assert.deepEqual(
    coinbase.ribbons.map((ribbon) => ribbon.tone),
    ["unknown", "other"],
  );
  // OP_RETURN carries nothing: a hairline that leaves the scale alone; dust keeps a visible floor.
  const data = drawn(entries("100000"), [
    { index: 0, value_sats: "0", script_type: "nulldata" },
    { index: 1, value_sats: "98000" },
    { index: 2, value_sats: "1" },
  ])!;
  assert.deepEqual(
    data.ribbons.map((ribbon) => Math.round(ribbon.width * 100) / 100),
    [32, 1, 31.36, 2],
  );
  assert.equal(
    flowRibbons({ shown: [], rest: null }, all(entries("1")), isOurs, null),
    null,
    "a withheld side draws nothing",
  );
});
