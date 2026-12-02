import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  checkCountReason,
  COUNT_DOOR,
  countBody,
  countedMessage,
  countOffer,
  countRefusal,
  gapLine,
  lastCountText,
  notSettledWords,
  parseCountSubmission,
  payableOf,
  refusalLine,
  stakedText,
  typedBack,
  type TreasuryAsset,
} from "./treasuryCount.js";
import { formatConsoleDateTime } from "./consoleDate.js";
import { countTreasuryRequest } from "../api/publicApi.js";
import { homeBalanceRows, networkCards } from "./homeBalances.js";
import { CONSOLE_COLORS, contrastRatio } from "../theme.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const ASSET = "6d0d2c7b-4e11-4f2e-9a1c-2f1d9f388b5a";

function asset(extra: Partial<TreasuryAsset> = {}): TreasuryAsset {
  return {
    asset_id: ASSET, symbol: "BTC", decimals: 8,
    custody: {
      amount: "0.00236473", treasury: "0.00136473", deposits: "0.001", deposits_complete: true, position: 120,
      block_hash: "00ab", read_at: "2026-09-24T10:00:00Z", source: "recorded",
    },
    counted: "0", gap: "0.00136473", gap_state: "countable", not_settled_reason: null,
    ledger: { confirmed: "0.001", held: "0", available: "0.001" },
    payable: "0.001",
    funding: { counted: false, reason: "family_off", counted_since: null, last_count: null },
    ...extra,
  };
}

const holder = { permissions: [COUNT_DOOR] };
const valid = { network_id: NETWORK, chain_asset_id: ASSET, position: 120, expected_gap: "0.00136473", reason: "Faucet top-up" };

test("a positive gap is uncounted money, and the exact amount stays in the tooltip", () => {
  assert.deepEqual(gapLine(asset()), { text: "0.00136473 BTC not counted", tone: "warning", exact: "0.00136473 BTC" });
  const long = gapLine(asset({ symbol: "ETH", gap: "0.337384327759544285" }));
  assert.equal(long?.text, "0.33738432… ETH not counted");
  assert.equal(long?.exact, "0.337384327759544285 ETH");
  assert.equal(gapLine(asset({ gap: "0", gap_state: "none" })), null);
});

test("a ledger above the chain is a red line, never a count", () => {
  const negative = asset({ gap: "-12.5", gap_state: "negative" });
  assert.deepEqual(gapLine(negative), { text: "The ledger counts 12.5 BTC more than the chain holds", tone: "negative", exact: "12.5 BTC" });
  assert.equal(countOffer(holder, negative), null, "a negative gap offers no button");
  assert.equal(countOffer({ permissions: ["*"] }, negative), null);
});

// Hand-written from treasurycustody: every reason the backend sends, and the two the overview adds.
const REASONS: [string, string, "warning" | "neutral"][] = [
  ["not_covered", "Waiting for the scanner to reach the reading", "neutral"],
  ["reading_orphaned", "The reading's block left the chain; waiting for a new reading", "neutral"],
  ["payout_landed_after_failure", "A payout marked failed landed on chain", "warning"],
  ["sweep_in_reconciliation", "A consolidation is waiting for reconciliation", "warning"],
  ["account_frozen", "A reorg froze this asset's ledger account", "warning"],
  ["movement_unconfirmed", "Waiting for a treasury movement to confirm", "neutral"],
  ["payout_unsettled", "Waiting for a payout to settle", "neutral"],
  ["sweep_unlinked", "Waiting for a sweep to be linked", "neutral"],
  ["movement_unposted", "Waiting for a treasury movement to reach the ledger", "neutral"],
  ["evaluating", "Checking the latest reading", "neutral"],
  ["awaiting_new_reading", "Counted at this reading; waiting for the next one", "neutral"],
];

test("with no gap to show, the line says why in words, and money in dispute takes the warning tone", () => {
  for (const [reason, text, tone] of REASONS) {
    const unsettled = asset({ counted: null, gap: null, gap_state: "not_settled", not_settled_reason: reason });
    assert.deepEqual(gapLine(unsettled), { text, tone, exact: null }, reason);
    assert.equal(countOffer(holder, unsettled), null, reason);
  }
  assert.deepEqual(gapLine(asset({ custody: null, counted: null, gap: null, gap_state: "not_read" })), { text: "Not read yet", tone: "neutral", exact: null });
  // Never hidden: an unknown reason or state is named.
  assert.deepEqual(gapLine(asset({ gap: null, gap_state: "not_settled", not_settled_reason: "new_rule" })), { text: "Not settled (new_rule)", tone: "warning", exact: null });
  assert.deepEqual(gapLine(asset({ gap: null, gap_state: "something_new" })), { text: "Not settled (something_new)", tone: "warning", exact: null });
  assert.equal(notSettledWords(null).text, "Not settled (no reason given)");
});

test("only a holder of the door is offered the Count, and only for a positive gap at a reading", () => {
  assert.equal(COUNT_DOOR, "custom:treasury.count");
  assert.equal(countOffer(holder, asset()), "count");
  assert.equal(countOffer({ permissions: ["*"] }, asset()), "count", "security_admin holds it through the wildcard");
  assert.equal(countOffer({ permissions: ["custom:balances.read", "custom:withdrawals.create", "custom:sweeps.run"] }, asset()), null);
  assert.equal(countOffer(undefined, asset()), null);
  assert.equal(countOffer(holder, asset({ gap_state: "none", gap: "0" })), null);
  // The state decides, not a stray positive figure.
  assert.equal(countOffer(holder, asset({ gap_state: "not_settled", not_settled_reason: "evaluating" })), null);
  assert.equal(countOffer(holder, asset({ gap_state: "negative" })), null);
  assert.equal(countOffer(holder, asset({ custody: null })), null);
  assert.equal(countOffer(holder, asset({ gap: "abc" })), null);
});

const needsCount = { counted: false, reason: "needs_count", counted_since: null, last_count: null };
const waiting = (extra: Partial<TreasuryAsset> = {}) => asset({ counted: "0.00136473", gap: "0", gap_state: "none", funding: needsCount, ...extra });

test("with no gap, an asset waiting for its first Count is offered a start, and no other asset is", () => {
  assert.equal(countOffer(holder, waiting()), "start");
  assert.equal(countOffer({ permissions: ["*"] }, waiting()), "start");
  assert.equal(countOffer({ permissions: ["custom:balances.read"] }, waiting()), null, "the Count's own door");
  // The backend starts only needs_count: a zero Count for any other reason is refused.
  for (const reason of ["family_off", "history_incomplete", "history_unproven", "over_the_cap", "catching_up", null]) {
    assert.equal(countOffer(holder, waiting({ funding: { ...needsCount, reason } })), null, String(reason));
  }
  assert.equal(countOffer(holder, waiting({ funding: { ...needsCount, counted: true, reason: null } })), null, "already counting");
  assert.equal(countOffer(holder, waiting({ custody: null })), null);
  // Only with no gap: waiting to settle, or an alarm, is never a start.
  assert.equal(countOffer(holder, waiting({ counted: null, gap: null, gap_state: "not_settled", not_settled_reason: "evaluating" })), null);
  assert.equal(countOffer(holder, waiting({ gap: "-0.5", gap_state: "negative" })), null);
  // A positive gap on such an asset is a Count, which starts the counting as well.
  assert.equal(countOffer(holder, waiting({ gap: "0.5", gap_state: "countable" })), "count");
});

test("a start is a Count of 0: a reason is required and nothing is typed back", () => {
  const start = { ...valid, expected_gap: "0" };
  assert.deepEqual(parseCountSubmission(start), { ok: true, value: start });
  assert.equal(parseCountSubmission({ ...start, reason: " " }).ok, false);
  // The backend's own spelling only.
  for (const zero of ["0.0", "00", "-0", "+0"]) assert.equal(parseCountSubmission({ ...start, expected_gap: zero, typed_amount: zero }).ok, false, zero);
  assert.deepEqual(parseCountSubmission(countBody(NETWORK, waiting(), "Start counting", "")), { ok: true, value: { ...start, reason: "Start counting" } });
});

test("a reason follows the backend's rule: 1 to 200 readable characters on one line", () => {
  assert.deepEqual(checkCountReason("  Faucet top-up  "), { ok: true, value: "Faucet top-up" });
  for (const blank of ["", "   ", undefined, null, 7]) assert.equal(checkCountReason(blank).ok, false, String(blank));
  assert.deepEqual(checkCountReason("   "), { ok: false, error: "A reason is required" });
  assert.deepEqual(checkCountReason("one\ntwo"), { ok: false, error: "Keep the reason on one line" });
  assert.equal(checkCountReason("tab\there").ok, false);
  assert.equal(checkCountReason("a".repeat(200)).ok, true);
  assert.equal(checkCountReason("a".repeat(201)).ok, false);
  // Characters, as the backend counts them: 200 Cyrillic letters fit, 201 do not.
  assert.equal(checkCountReason("я".repeat(200)).ok, true);
  assert.match((checkCountReason("я".repeat(201)) as { error: string }).error, /at most 200 characters/);
  // A line or paragraph separator, and what a reader sees as nothing, as the backend refuses them.
  assert.deepEqual(checkCountReason("one\u2028two"), { ok: false, error: "Keep the reason on one line" });
  assert.deepEqual(checkCountReason("one\u2029two"), { ok: false, error: "Keep the reason on one line" });
  for (const unreadable of ["\u2800", "\u3164", "\ufe0f", "pay\u200bout", "x\u0378y"]) {
    assert.match((checkCountReason(unreadable) as { error: string }).error, /visible characters/, JSON.stringify(unreadable));
  }
});

test("typing the amount back must give the gap itself", () => {
  assert.equal(typedBack("0.00136473", "0.00136473"), true);
  assert.equal(typedBack(" 0.001364730 ", "0.00136473"), true, "trailing zeros are the same amount");
  for (const typed of ["0.0013647", "0.00136474", "1,000", "+0.00136473", "", "abc", null, undefined]) {
    assert.equal(typedBack(typed, "0.00136473"), false, String(typed));
  }
  assert.equal(typedBack("1000", "1,000"), false);
});

test("a submission is checked at the boundary, and only with the amount typed back", () => {
  const typed = { ...valid, typed_amount: "0.00136473" };
  assert.deepEqual(parseCountSubmission(typed), { ok: true, value: valid });
  assert.deepEqual(parseCountSubmission({ ...valid, reason: "  Faucet top-up ", typed_amount: " 0.001364730 ", extra: 1 }), { ok: true, value: valid });
  for (const wrong of [undefined, "", "junk", "0.00136474", "0.0013647"]) {
    assert.deepEqual(parseCountSubmission({ ...valid, typed_amount: wrong }), { ok: false, error: "Type the amount exactly as shown to count it" }, String(wrong));
  }

  const refused = (body: unknown) => parseCountSubmission(body);
  for (const [field, value] of [
    ["network_id", "tron' OR 1=1"], ["chain_asset_id", undefined],
    ["position", -1], ["position", 1.5], ["position", "120"], ["position", 2 ** 53], ["position", null],
    ["expected_gap", "0.0"], ["expected_gap", "-1"], ["expected_gap", "1e3"], ["expected_gap", 1], ["expected_gap", ""],
    ["reason", ""], ["reason", "a\nb"],
  ] as const) {
    assert.equal(refused({ ...typed, [field]: value }).ok, false, `${field} = ${String(value)}`);
  }
  for (const body of [null, undefined, "text", []]) assert.equal(refused(body).ok, false, String(body));
});

test("the backend gets exactly its five fields, with the console's audit event: the asset names its network", () => {
  const request = countTreasuryRequest(valid, "0b8f7c0e-1f2a-4d3b-9c4d-5e6f7a8b9c0d");
  const { network_id: _network, chain_asset_id: asset_id, ...counted } = valid;
  assert.deepEqual(request, { asset_id, ...counted, console_audit_event_id: "0b8f7c0e-1f2a-4d3b-9c4d-5e6f7a8b9c0d" });
  assert.deepEqual(Object.keys(request).sort(), ["asset_id", "console_audit_event_id", "expected_gap", "position", "reason"]);
});

test("the dialog posts the reading it showed, and what was typed", () => {
  assert.deepEqual(countBody(NETWORK, asset(), "Faucet top-up", "0.00136473"), {
    network_id: NETWORK, chain_asset_id: ASSET, position: 120, expected_gap: "0.00136473", reason: "Faucet top-up", typed_amount: "0.00136473",
  });
  assert.equal(parseCountSubmission(countBody(NETWORK, asset(), "Faucet top-up", "0.00136473")).ok, true);
  assert.equal(parseCountSubmission(countBody(NETWORK, asset(), "Faucet top-up", "")).ok, false, "a Count with nothing typed back");
  assert.equal(parseCountSubmission(countBody(NETWORK, asset({ custody: null }), "Faucet top-up", "0.00136473")).ok, false);
});

test("every refusal reads in plain words", () => {
  const conflict = (code: string, rule?: string) => countRefusal(409, { error: { code, message: "backend words", rule } });
  assert.equal(conflict("reading_moved"), "Nothing was counted: the treasury was read again. Review the new gap, then count.");
  assert.equal(conflict("count_stale"), "Nothing was counted: the gap changed or was just counted. Review the new gap.");
  assert.equal(conflict("nothing_to_count"), "Nothing was counted: the ledger already counts everything the treasury holds.");
  assert.equal(conflict("negative_gap"), "Nothing was counted: the ledger counts more than the treasury holds. That is an alarm, not a count.");
  assert.equal(conflict("not_settled", "payout_unsettled"), "Nothing was counted: waiting for a payout to settle. Try again once it clears.");
  assert.equal(conflict("not_settled", "payout_landed_after_failure"), "Nothing was counted: a payout marked failed landed on chain. Resolve it first.");
  assert.equal(conflict("not_settled", "not_read"), "Nothing was counted: not read yet. Try again once it clears.");
  // Anything else is shown as its sender wrote it.
  assert.equal(conflict("brand_new"), "backend words (brand_new)");
  assert.equal(countRefusal(400, { error: { code: "invalid_request", message: "reason must be 1 to 200 printable characters" } }), "reason must be 1 to 200 printable characters (invalid_request)");
  assert.equal(countRefusal(403, { error: "Your role does not hold custom:treasury.count" }), "Your role does not hold custom:treasury.count");
  assert.equal(countRefusal(502, null), "The request failed with status 502");
});

test("payable is found by asset across networks, and unknown is null, never 0", () => {
  const networks = [{ assets: [asset({ asset_id: "a", payable: "1.5" })] }, { assets: [asset({ asset_id: "b", payable: "0" })] }];
  assert.equal(payableOf(networks, "a"), "1.5");
  assert.equal(payableOf(networks, "b"), "0");
  assert.equal(payableOf(networks, "c"), null);
  assert.equal(payableOf(null, "a"), null);
  assert.equal(payableOf([{ assets: [{ asset_id: "a", payable: 7 }] }], "a"), null);
});

test("the last count names who, when and how much; a start names who started counting", () => {
  const last = { position: 120, at: "2026-09-24T10:05:00Z", by: "ops@example.com", amount: "0.00136473" };
  const counted = asset({ funding: { counted: true, reason: null, counted_since: "2026-09-24T10:05:00Z", last_count: last } });
  assert.equal(lastCountText(counted, (value) => `at ${String(value)}`), "Last count: 0.00136473 BTC by ops@example.com, at 2026-09-24T10:05:00Z");
  const started = asset({ funding: { counted: true, reason: null, counted_since: "2026-09-24T10:05:00Z", last_count: { ...last, amount: "0" } } });
  assert.equal(lastCountText(started, (value) => `at ${String(value)}`), "Counting started by ops@example.com, at 2026-09-24T10:05:00Z");
  assert.equal(lastCountText(asset(), String), null);
});

test("staked money is a line of its own, never in the on-chain figure or the gap", () => {
  const custody = asset().custody!;
  const staking = asset({ symbol: "TRX", custody: { ...custody, staked: "1000.123456" } });
  assert.deepEqual(stakedText(staking), {
    text: "1,000.123456 TRX staked",
    title: "1000.123456 TRX staked at the treasury: not spendable, and not in On chain",
  });
  assert.equal(stakedText(asset({ symbol: "TRX", custody: { ...custody, staked: "1000.123456789" } }))?.text, "1,000.12345678… TRX staked");
  assert.equal(stakedText(asset({ custody: { ...custody, staked: "0" } })), null);
  assert.equal(stakedText(asset({ custody: { ...custody, staked: null } })), null);
  assert.equal(stakedText(asset()), null, "a reading from before the field");
  assert.equal(stakedText(asset({ custody: null })), null);
  assert.deepEqual(gapLine(staking), gapLine(asset({ symbol: "TRX" })));
});

const SINCE = "2026-10-13T09:30:00Z";
const date = (value: unknown) => (value === SINCE ? "13 Oct 2026, 09:30" : "");

test("a refused asset says beside its 0 why, since when, what waits and what lifts it", () => {
  const frozen = asset({ symbol: "USDT", payable: "0", transfer_refusal: { code: "token_refuses_the_treasury", since: SINCE } });
  assert.equal(refusalLine(frozen, date),
    "USDT refuses the treasury's own transfer since 13 Oct 2026, 09:30: its sweeps wait and its payouts fail. " +
    "Settle it with the issuer; this lifts by itself once USDT accepts the treasury's own transfer again.");
  // Solana's, XRPL's and Bitcoin's rows are their nodes' dry runs: no sweep waits on them.
  const node = asset({ symbol: "XRP", payable: "0", transfer_refusal: { code: "node_refuses_the_transfer", since: SINCE } });
  const line = refusalLine(node, date) ?? "";
  assert.match(line, /^The network's node refuses XRP payouts since 13 Oct 2026, 09:30: they fail before signing\./);
  assert.match(line, /"the node refuses a payout"/);
  assert.match(line, /lifts by itself once a payout's dry run passes\.$/);
  assert.doesNotMatch(line, /sweep|issuer/);
  assert.equal(refusalLine(asset({ transfer_refusal: { code: "a_future_cause", since: SINCE } }), date),
    "BTC payouts are refused since 13 Oct 2026, 09:30 (a_future_cause).");
  assert.equal(refusalLine(asset({ transfer_refusal: null }), date), null);
  assert.equal(refusalLine(asset(), date), null, "a backend from before the field");
});

test("Home and the network page show the refusal, readable in either theme", () => {
  // Home: the refusal is a warning line in its network's strip, beside what it holds (its card is the S surface).
  const homeRow = () => homeBalanceRows([{ network_id: NETWORK, name: "Bitcoin", namespace: "bip122", assets: [asset()] }], [], null, [], Date.parse(SINCE))[0];
  const home = readFileSync(new URL("./Overview.vue", import.meta.url), "utf8");
  const refusal = refusalLine(asset({ symbol: "USDT", transfer_refusal: { code: "token_refuses_the_treasury", since: SINCE } }), formatConsoleDateTime)!;
  const [card] = networkCards([{ ...homeRow(), refusal }], [], null);
  assert.deepEqual(card.notes.find((note) => note.text === refusal), { text: refusal, tone: "warning" });
  assert.match(home, /<p v-for="note in card\.notes" :key="note\.text" class="s-note m-0" :class="NOTE_TONES\[note\.tone\]"/);
  assert.match(home, /const NOTE_TONES: Record<string, string> = \{ positive: "s-good", warning: "s-warn", negative: "s-bad", neutral: "s-muted" \};/);
  assert.match(readFileSync(new URL("./console.css", import.meta.url), "utf8"), /html\.dark \.s-warn \{ color: #F2B45C; \}/);
  // The network page: the attention list names it (networkPage.test.ts) and the asset's mark in Details says it in full.
  const page = readFileSync(new URL("./NetworkDetail.vue", import.meta.url), "utf8");
  assert.match(page, /const refusal = refusalLine\(asset, formatConsoleDateTime\);/);
  assert.match(page, /\.\.\.\(refusal \? \[\{ text: refusal, warn: true \}\] : \[\]\)/);
  assert.doesNotMatch(page, /asset\.payable/);
  const panel = readFileSync(new URL("./AssetsPanel.vue", import.meta.url), "utf8");
  assert.match(panel, /<NoteMark v-if="treasury\?\.\[asset\.id\]\?\.note" :text="treasury\[asset\.id\]\.note" :label="`About \$\{asset\.symbol\}`" \/>/);
  assert.equal(CONSOLE_COLORS.consoleWarning, "#F2B45C");
  assert.ok(contrastRatio(CONSOLE_COLORS.consoleWarning, CONSOLE_COLORS.consoleSurface) >= 4.5);
});

test("the network page offers the Count and the start only through countOffer, and shows no payable", () => {
  const page = readFileSync(new URL("./NetworkDetail.vue", import.meta.url), "utf8");
  const lines = readFileSync(new URL("./networkPage.ts", import.meta.url), "utf8");
  // The only Count on the page is an attention line's button, whose offer countOffer decides (networkPage.test.ts).
  assert.match(lines, /const offer = countOffer\(input\.adminUser, asset\);/);
  assert.equal(page.match(/counter\?\.open\(/g)?.length, 1);
  assert.match(page, /<button v-else-if="line\.count\?\.offer" type="button" class="s-btn" @click="counter\?\.open\(line\.count\.asset\)">\{\{ line\.count\.offer === 'start' \? 'Start counting…' : 'Count…' \}\}<\/button>/);
  assert.equal(page.match(/<TreasuryCount /g)?.length, 1);
  assert.match(page, /<TreasuryCount ref="counter" :network-id="id" @counted=/);
  // No fee-reduced figure outside a payout (FEES-ONLY-AT-TRANSFER): neither the hero nor Details reads payable.
  assert.doesNotMatch(lines, /payable/);
  assert.doesNotMatch(page, /Ready to pay out|Available for payouts/);
  assert.match(lines, /helper: \[shown\.verifying \? "Verifying" : "", stakedText\(asset\)\?\.text \?\? ""\]\.filter\(Boolean\)\.join\(" · "\),/);
  assert.match(page, /\.\.\.\(stakedText\(asset\) \? \[\{ text: stakedText\(asset\)!\.text, warn: false \}\] : \[\]\)/);
  const dialog = readFileSync(new URL("./TreasuryCount.vue", import.meta.url), "utf8");
  assert.match(dialog, /fetch\("\/admin\/api\/treasury\/counts"/);
  assert.match(dialog, /parseCountSubmission\(countBody\(props\.networkId, shown\.value, reason\.value, typed\.value\)\)/);
  assert.match(dialog, /async function open\(asset: TreasuryAsset\) \{\s*shown\.value = JSON\.parse\(JSON\.stringify\(asset\)\) as TreasuryAsset;/);
  assert.match(dialog, /const starting = computed\(\(\) => shown\.value\?\.gap_state === "none"\)/);
  // A Count asks for the amount typed back on every network; a start credits nothing, so it asks for none.
  assert.match(dialog, /<template v-if="!starting">\s*<label :for="`\$\{uid\}-typed`">Type \{\{ shown\.gap \}\} to confirm<\/label>/);
  assert.doesNotMatch(dialog, /mainnet|\bmode\b/i);
  assert.match(dialog, /From now on, \{\{ shown\.symbol \}\} top-ups and outside spends count by themselves\./);
});

test("a landed Count says what it credited, from the backend's answer", () => {
  assert.equal(countedMessage({ gap: "61.889039", counted: "2000" }, "TRX", false), "Counted 61.889039 TRX.");
  assert.equal(countedMessage({ gap: "0.123456789" }, "ETH", false), "Counted 0.12345678… ETH.");
  // A start credits nothing; an answer without a gap does not invent one.
  assert.equal(countedMessage({ gap: "0" }, "ETH", true), "ETH top-ups now count by themselves.");
  for (const body of [null, {}, { gap: "0" }, { gap: "junk" }, "text"]) {
    assert.equal(countedMessage(body, "BTC", false), "Counted BTC.", JSON.stringify(body));
  }
});

test("the Count's message speaks from the page once the dialog has closed, and outlives the button", () => {
  const dialog = readFileSync(new URL("./TreasuryCount.vue", import.meta.url), "utf8");
  // A toast, said once the dialog closed (the page is inert while it is open); it outlives the line the refresh ends,
  // and a later Count's dialog never shows it.
  const landed = dialog.slice(dialog.indexOf("if (response.ok) {"), dialog.indexOf("failure.value = countRefusal"));
  assert.match(landed, /const message = countedMessage\(body, shown\.value\.symbol, starting\.value\);/);
  assert.ok(landed.indexOf("dialog.value?.close();") < landed.indexOf('adminforth.alert({ variant: "success", message });'),
    "the message was said into the inert page");
  assert.ok(landed.indexOf('adminforth.alert({ variant: "success", message });') < landed.indexOf('emit("counted");'));
  // The dialog is the page's one, outside the attention lines: a refresh that ends a line keeps it open, refusal and all.
  const page = readFileSync(new URL("./NetworkDetail.vue", import.meta.url), "utf8");
  const list = page.slice(page.indexOf('<ul role="list" class="s-lines">'), page.indexOf("</ul>", page.indexOf('<ul role="list" class="s-lines">')));
  assert.doesNotMatch(list, /<TreasuryCount /);
  assert.ok(page.indexOf("<TreasuryCount ") > page.indexOf("</ul>", page.indexOf('<ul role="list" class="s-lines">')));
  assert.doesNotMatch(page.slice(page.indexOf("<TreasuryCount "), page.indexOf(">", page.indexOf("<TreasuryCount "))), /v-if/);
});
