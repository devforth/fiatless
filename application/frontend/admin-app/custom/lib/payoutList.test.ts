import assert from "node:assert/strict";
import test from "node:test";

import { DEFAULT_QUERY, ledgerFilters, type LedgerQuery } from "./ledgerQuery.js";
import {
  DEFAULT_SORT,
  PAGE_SIZE,
  pageOf,
  payoutDetails,
  payoutFee,
  payoutRow,
  payoutSort,
  referenceText,
  rowUsd,
  sortHeads,
  usdOf,
} from "./payoutList.js";

const WHEN = Date.parse("2026-11-21T12:00:00Z");
const query = (patch: Partial<LedgerQuery> = {}): LedgerQuery => ({ ...DEFAULT_QUERY, sort: DEFAULT_SORT, ...patch });
const payoutFilters = (
  asked: LedgerQuery,
  canReadDestination: boolean,
  assetIds = (_symbol: string) => [] as string[],
) => ledgerFilters("payouts", asked, { sender: false, recipient: canReadDestination }, WHEN, { assetIds });

test("each filter becomes the AdminForth filter the list reads with, and none by default", () => {
  assert.deepEqual(payoutFilters(query(), true), []);
  assert.deepEqual(payoutFilters(query({ status: "broadcast", network: "n-1" }), true), [
    { field: "status", operator: "eq", value: "broadcast" },
    { field: "blockchain_id", operator: "eq", value: "n-1" },
  ]);
  // Whole UTC days of the creation: from the first day's start up to the end of the last.
  assert.deepEqual(payoutFilters(query({ when: "custom", from: "2026-11-01", to: "2026-11-21" }), true), [
    { field: "created_at", operator: "gte", value: "2026-11-01T00:00:00.000Z" },
    { field: "created_at", operator: "lt", value: "2026-11-22T00:00:00.000Z" },
  ]);
  assert.deepEqual(payoutFilters(query({ when: "custom", to: "2026-12-31" }), true), [
    { field: "created_at", operator: "lt", value: "2027-01-01T00:00:00.000Z" },
  ]);
  // A day the browser could not parse is no filter, never an error page.
  assert.deepEqual(payoutFilters(query({ when: "custom", from: "2026-13-40", to: "soon" }), true), []);
  assert.deepEqual(payoutFilters(query({ q: "  refund-2291 " }), true), [
    {
      operator: "or",
      subFilters: [
        { field: "external_id", operator: "ilike", value: "refund-2291" },
        { field: "id", operator: "ilike", value: "refund-2291" },
        { field: "destination_address", operator: "ilike", value: "refund-2291" },
      ],
    },
  ]);
  // An asset by its symbol is its assets on every network, by id; one exactly, by its id; a symbol no asset has, none.
  assert.deepEqual(
    payoutFilters(query({ asset: "USDT" }), true, () => ["a-1", "a-2"]),
    [{ field: "chain_asset_id", operator: "in", value: ["a-1", "a-2"] }],
  );
  assert.deepEqual(payoutFilters(query({ scope: { chain_asset_id: "a-1" } }), true), [
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
  ]);
  assert.deepEqual(payoutFilters(query({ asset: "NONE" }), true), [
    { field: "chain_asset_id", operator: "in", value: ["00000000-0000-0000-0000-000000000000"] },
  ]);
});

test("a search matches its text literally, never as a LIKE pattern", () => {
  const [search] = payoutFilters(query({ q: "50%_off\\" }), true) as unknown as [{ subFilters: { value: string }[] }];
  assert.deepEqual(
    search.subFilters.map((filter) => filter.value),
    Array(3).fill("50\\%\\_off\\\\"),
  );
});

test("a viewer without the destination key never filters or sorts by it", () => {
  const [search] = payoutFilters(query({ q: "TRefund" }), false) as unknown as [{ subFilters: { field: string }[] }];
  assert.deepEqual(
    search.subFilters.map((filter) => filter.field),
    ["external_id", "id"],
  );
  assert.deepEqual(payoutSort({ field: "destination_address", up: true }, false), payoutSort(DEFAULT_SORT, false));
  assert.equal(sortHeads(DEFAULT_SORT, false).find((head) => head.label === "To")?.sortable, false);
  assert.equal(sortHeads(DEFAULT_SORT, true).find((head) => head.label === "To")?.sortable, true);
  const everything = query({ q: "x", status: "queued", network: "n", when: "custom", from: "2026-11-01" });
  assert.doesNotMatch(JSON.stringify(payoutFilters(everything, false)), /destination/);
  // A sort the list does not have reads newest first.
  assert.deepEqual(payoutSort({ field: "event_time", up: true }, true), payoutSort(DEFAULT_SORT, true));
});

test("a sort reads newest first by default and breaks ties by id, so pages never repeat a row", () => {
  assert.deepEqual(payoutSort(DEFAULT_SORT, true), [
    { field: "created_at", direction: "desc" },
    { field: "id", direction: "desc" },
  ]);
  assert.deepEqual(payoutSort({ field: "amount", up: true }, true), [
    { field: "amount", direction: "asc" },
    { field: "id", direction: "asc" },
  ]);
  const heads = sortHeads({ field: "amount", up: true }, true);
  assert.deepEqual(
    heads.map((head) => head.label),
    ["Reference", "Network", "To", "Status", "Amount", "Created"],
  );
  assert.deepEqual(
    heads.map((head) => head.sr),
    [", sort", ", sort", ", sort", ", sort", ", sorted up", ", sort"],
  );
  assert.deepEqual(
    heads.filter((head) => head.end).map((head) => head.label),
    ["Amount", "Created"],
  );
});

test("a page is ten rows; its range and arrows stay inside the total", () => {
  assert.equal(PAGE_SIZE, 10);
  assert.deepEqual(pageOf(0, 16), { page: 0, offset: 0, range: "1–10 of 16", first: true, last: false });
  assert.deepEqual(pageOf(1, 16), { page: 1, offset: 10, range: "11–16 of 16", first: false, last: true });
  // A page past the end (the list shrank under a live refresh) falls back to the last one.
  assert.deepEqual(pageOf(5, 16), { page: 1, offset: 10, range: "11–16 of 16", first: false, last: true });
  assert.deepEqual(pageOf(0, 0), { page: 0, offset: 0, range: "0 of 0", first: true, last: true });
  assert.deepEqual(pageOf(-3, 10), { page: 0, offset: 0, range: "1–10 of 10", first: true, last: true });
});

test("a console payout's reference reads as the console's, short", () => {
  assert.equal(referenceText("refund-2291"), "refund-2291");
  assert.equal(referenceText("console:5c0e7f3a-41b2-4c7e-9a1d-27c4b19d0f58"), "Console · 5c0e7f…");
  assert.equal(referenceText(null), "—");
  assert.equal(referenceText(""), "—");
});

const NOW = Date.parse("2026-11-21T12:04:00Z");
const waiting = {
  id: "5c0e7f3a-41b2-4c7e-9a1d-27c4b19d0f58",
  external_id: "refund-2291",
  status: "queued",
  amount: "0.0085",
  _asset_symbol: "BTC",
  _chain_name: "Bitcoin",
  _chain_network: "SIGNET",
  destination_address: "tb1q3msampledestinationzq8x4n7w2k5v9cy3gde",
  created_at: "2026-11-21T09:58:00Z",
  fee_policy: "normal",
  last_error: "treasury_funds_insufficient",
  _fee: null,
};

test("a row shows money leaving, the network as people say it, and a waiting payout in the attention colour", () => {
  const row = payoutRow(waiting, { canReadDestination: true, now: NOW });
  assert.equal(row.ref, "refund-2291");
  assert.equal(row.network, "Bitcoin Signet");
  assert.equal(row.chain, "Bitcoin");
  assert.equal(row.amount, "−0.0085 BTC");
  assert.equal(row.to, "tb1q3m…3gde");
  assert.equal(row.toFull, "tb1q3msampledestinationzq8x4n7w2k5v9cy3gde");
  assert.equal(row.idShort, "5c0e7f…9d0f58");
  assert.equal(row.ago, "2 h ago");
  assert.deepEqual(
    [row.word, row.tone, row.icon, row.reason],
    ["Queued", "warn", "warning", "Waiting for treasury funds"],
  );
  // A Bitcoin payout pays its one fee: its stored "normal" is no choice to show.
  assert.equal(row.fee, "—");
  assert.equal(row.href, `/resource/withdrawals/show/${waiting.id}`);
});

test("a row's dollars are its own rate as it confirmed, and unknown without one, never today's price", () => {
  assert.equal(payoutRow({ ...waiting, _usd_rate: "90000" }, { canReadDestination: true, now: NOW }).usd, "≈ $765");
  assert.equal(payoutRow({ ...waiting, _usd_rate: null }, { canReadDestination: true, now: NOW }).usd, "—");
  assert.equal(payoutRow(waiting, { canReadDestination: true, now: NOW }).usd, "—");
  assert.equal(rowUsd("-2", "1.5"), "≈ $3");
  assert.equal(rowUsd("2", "0"), "—");
  assert.equal(rowUsd("2", "not a number"), "—");
});

test("a row the viewer may not read the destination of says Withheld and offers no copy", () => {
  const { destination_address: _withheld, ...stripped } = waiting;
  const row = payoutRow(stripped, { canReadDestination: false, now: NOW });
  assert.equal(row.to, "Withheld");
  assert.equal(row.toFull, null);
});

test("a fee is what the chain charged in the network's coin, the policy while unsent, and none for a failure", () => {
  assert.equal(
    payoutFee({ status: "confirmed", _fee: "0.000042000000000000", _fee_symbol: "ETH", fee_policy: "normal" }),
    "0.000042 ETH",
  );
  assert.equal(payoutFee({ status: "queued", _fee: null, fee_policy: "fast", _chain_code: "ethereum" }), "Fast");
  // Only EVM prices a payout by its policy: a Tron payout's stored "normal" says nothing.
  assert.equal(payoutFee({ status: "queued", _fee: null, fee_policy: "normal", _chain_code: "tron" }), "—");
  assert.equal(payoutFee({ status: "failed", _fee: null, fee_policy: "normal" }), "None");
  // A failure that spent its fee on chain shows the fee.
  assert.equal(payoutFee({ status: "failed", _fee: "13.84", _fee_symbol: "TRX", fee_policy: "normal" }), "13.84 TRX");
  assert.equal(payoutFee({ status: "queued" }), "—");
});

const detail = (record: Record<string, unknown>, options: Partial<Parameters<typeof payoutDetails>[1]> = {}) =>
  payoutDetails(record, { canReadDestination: true, canReadTag: true, inTreasury: null, now: NOW, ...options });

test("a waiting payout's details: where it goes, how long it waited, what the treasury holds, and its id", () => {
  const { rows, why } = detail(waiting, { inTreasury: "0.0081 BTC" });
  assert.deepEqual(
    rows.map((row) => `${row.label}=${row.value}`),
    [
      "Network=Bitcoin Signet",
      "To=tb1q3m…3gde",
      "Requested=2 h ago",
      "In the treasury=0.0081 BTC",
      "Requested by=API",
      "Payout ID=5c0e7f…9d0f58",
    ],
  );
  assert.equal(rows[0].chain, "Bitcoin");
  assert.deepEqual([rows[1].copy, rows[1].what], [waiting.destination_address, "address"]);
  assert.deepEqual([rows[5].copy, rows[5].what], [waiting.id, "payout ID"]);
  assert.match(why, /treasury cannot fund it yet/);
});

test("a sent payout's details: the fee in the network's coin, its block, times, who asked, the hash; the destination sits on top", () => {
  const sent = {
    id: "a41c9e07-3d5b-4f82-b6c1-90e2d477b2d0",
    external_id: "console:5e2d1f8a-3c4b-4d6e-8f90-1a2b3c4d5e6f",
    status: "confirmed",
    attempt_count: 1,
    max_attempts: 10,
    amount: "0.4",
    _asset_symbol: "ETH",
    _chain_name: "Ethereum",
    _chain_network: "SEPOLIA",
    destination_address: "0x52c9d0c0ffee5a11ab1e7e57add2e550f00db7e4",
    created_at: "2026-11-21T08:47:00Z",
    completed_at: "2026-11-21T08:52:00Z",
    _fee: "0.000042",
    _fee_symbol: "ETH",
    _block: "9411333",
    tx_hash: "0x8d3f5a11ab1ec0ffee7e57add2e550f00dbabe007e57decaf5a11ab1e0ffc41a",
  };
  const { rows, why } = detail(sent);
  assert.deepEqual(
    rows.map((row) => row.label),
    ["Network", "Fee", "Block", "Created", "Confirmed", "Requested by", "Hash", "Payout ID"],
  );
  assert.deepEqual(
    rows.slice(1, 3).map((row) => row.value),
    ["0.000042 ETH", "9,411,333"],
  );
  assert.equal(rows.find((row) => row.label === "Requested by")?.value, "Console");
  assert.deepEqual(rows.find((row) => row.label === "Hash")?.copy, sent.tx_hash);
  assert.equal(why, "");
});

test("an XRPL payout's details name its tag, None without one, and Withheld for a viewer without the tag's key", () => {
  const xrpl = {
    ...waiting,
    _chain_code: "xrpl",
    _chain_name: "XRPL",
    _chain_network: "TESTNET",
    destination_tag: "7",
  };
  const tag = (record: Record<string, unknown>, canReadTag = true) =>
    detail(record, { canReadTag }).rows.find((row) => row.label === "Tag");
  assert.deepEqual([tag(xrpl)?.value, tag(xrpl)?.muted], ["7", undefined]);
  assert.equal(tag({ ...xrpl, destination_tag: null })?.value, "None");
  const { destination_tag: _withheld, ...stripped } = xrpl;
  assert.deepEqual([tag(stripped, false)?.value, tag(stripped, false)?.muted], ["Withheld", true]);
  assert.equal(tag(waiting), undefined, "only XRPL takes a tag");
});

test("details never show a withheld destination, and name a failure's own words", () => {
  const { destination_address: _withheld, ...stripped } = waiting;
  const to = detail(stripped, { canReadDestination: false }).rows.find((row) => row.label === "To");
  assert.deepEqual([to?.value, to?.copy, to?.muted], ["Withheld", undefined, true]);
  const failed = detail({
    ...waiting,
    status: "failed",
    failure_code: "node_rejected",
    failure_message: "rpc: nonce too low",
    last_error: "rpc: nonce too low",
    attempt_count: 3,
    max_attempts: 10,
    completed_at: "2026-11-21T10:00:00Z",
  });
  assert.deepEqual(
    failed.rows.filter((row) => ["Attempts", "Error"].includes(row.label)).map((row) => `${row.label}=${row.value}`),
    ["Attempts=3 / 10", "Error=rpc: nonce too low"],
  );
  assert.match(failed.why, /node refused a broadcast/);
});

test("Available in dollars only from a fresh, usable price of the asset's coin, found by its code", () => {
  const rate = {
    coin_code: "usdt",
    price: "1.0002",
    status: "fresh",
    usable_for_quote: true,
    expires_at: "2026-11-21T12:10:00Z",
  };
  assert.equal(usdOf("850", "usdt", [rate as never], NOW), "≈ $850");
  assert.equal(usdOf("850", "other", [rate as never], NOW), "");
  assert.equal(
    usdOf("850", "usdt", [{ ...rate, expires_at: "2026-11-21T12:00:00Z" } as never], NOW),
    "",
    "an expired price",
  );
  assert.equal(
    usdOf("850", "usdt", [{ ...rate, usable_for_quote: false } as never], NOW),
    "",
    "a price not fit to quote",
  );
  assert.equal(usdOf(null, "usdt", [rate as never], NOW), "");
});
