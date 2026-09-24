import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  chainAge,
  chainPosition,
  chainRecordId,
  chainScannerState,
  explorerAddressUrl,
  fundingNotes,
  HISTORY_UNCERTIFIABLE,
  networkHeadline,
  networkStatus,
  sweepingLabel,
  sweepPolicyText,
  treasuryHistoryFailure,
} from "./chainStatus.js";

const now = Date.parse("2026-09-17T12:00:00Z");
const live = { last_successful_scan_at: "2026-09-17T11:59:57Z", scanner_stale: false, scanner_lag: "0", halted_at: null };

test("scanner state: halts take priority, a stale flag or a five-minute silence is a stall", () => {
  assert.equal(chainScannerState(live, now), "Scanning");
  assert.equal(chainScannerState(live, now + 300_000), "Stalled");
  assert.equal(chainScannerState({ ...live, scanner_stale: true }, now), "Stalled");
  assert.equal(chainScannerState({ ...live, halted_at: "2026-09-17T11:59:55Z" }, now), "Halted");
  assert.equal(chainScannerState({}, now), "Waiting");
  assert.equal(chainAge(live.last_successful_scan_at, now), "3 s ago");
  assert.equal(chainAge(null, now), "not recorded");
});

test("network status is one of five words, in priority order", () => {
  assert.deepEqual(networkStatus(live, "completed", now), { label: "Healthy", tone: "positive" });
  assert.deepEqual(networkStatus(undefined, "completed", now), { label: "Not running", tone: "neutral" });
  assert.deepEqual(networkStatus({ ...live, scanner_lag: "1" }, "completed", now), { label: "1 block behind", tone: "warning" });
  assert.equal(networkStatus({ ...live, scanner_lag: "12345" }, "completed", now).label, "12,345 blocks behind");
  assert.equal(networkStatus({ ...live, scanner_lag: null }, "completed", now).label, "Healthy");
  // A halt outranks a failed history, which outranks a stalled scanner, which outranks lag.
  assert.deepEqual(networkStatus({ ...live, halted_at: "2026-09-17T11:00:00Z", scanner_lag: "9" }, "failed", now), { label: "Halted", tone: "negative" });
  assert.deepEqual(networkStatus({ ...live, scanner_stale: true, scanner_lag: "9" }, "failed", now), { label: "History failed", tone: "negative" });
  assert.deepEqual(networkStatus({ ...live, scanner_stale: true, scanner_lag: "9" }, "completed", now), { label: "Not running", tone: "warning" });
  assert.deepEqual(networkStatus({ ...live, last_successful_scan_at: null }, "pending", now), { label: "Not running", tone: "warning" });
  // An unfinished history is not a failure.
  assert.equal(networkStatus(live, "pending", now).label, "Healthy");
});

test("sweeping never says on without a policy row", () => {
  const policy = { minimum_sweep_amount: "10" };
  const bare = { minimum_sweep_amount: null };
  assert.equal(sweepingLabel(undefined), "—");
  assert.equal(sweepingLabel({ lane_enabled: false, assets: [policy, policy] }), "Off");
  assert.equal(sweepingLabel({ lane_enabled: true, assets: [] }), "No policy");
  assert.equal(sweepingLabel({ lane_enabled: true, assets: [bare, bare] }), "No policy");
  assert.equal(sweepingLabel({ lane_enabled: true, assets: [policy, bare] }), "1 asset");
  assert.equal(sweepingLabel({ lane_enabled: true, assets: [policy, policy, bare] }), "2 assets");
  for (const label of ["—", "Off", "No policy", "1 asset", "2 assets"]) assert.doesNotMatch(label, /\bon\b/i);
});

test("the network headline reads position, scan age, history and the confirmation rule", () => {
  const count = { mode: "count", required_confirmation_count: 12, target_phase: null };
  assert.deepEqual(networkHeadline(live, "completed", count, now), ["at head", "scanned 3 s ago", "history complete", "12 confirmations required"]);
  assert.deepEqual(
    networkHeadline({ ...live, scanner_lag: "40" }, "pending_backfill", { mode: "phase", required_confirmation_count: null, target_phase: "finalized" }, now),
    ["40 blocks behind", "scanned 3 s ago", "history pending backfill", "confirms when finalized"],
  );
  // Halted: the position is not claimed; not scanned here: nothing about the scanner is claimed.
  assert.deepEqual(networkHeadline({ ...live, halted_at: "2026-09-17T11:00:00Z" }, null, null, now), ["scanned 3 s ago"]);
  assert.deepEqual(networkHeadline({ scanner_lag: "0" }, undefined, undefined, now), ["at head", "never scanned"]);
  assert.deepEqual(networkHeadline(undefined, "completed", count, now), ["history complete", "12 confirmations required"]);
});

test("sweep policy text keeps exact amounts and drops a zero retain", () => {
  assert.equal(sweepPolicyText(null, null), "—");
  assert.equal(sweepPolicyText("10.000000000000000000", "0.000000000000000000"), "≥ 10");
  assert.equal(sweepPolicyText("0.000000000000000001", "2.5"), "≥ 0.000000000000000001 · keep 2.5");
  assert.equal(sweepPolicyText("123456789012345678901234567890.1", null), "≥ 123456789012345678901234567890.1");
});

test("treasury explorer links follow each family's address route, or none", () => {
  assert.equal(explorerAddressUrl("https://sepolia.etherscan.io/tx/{{tx_id}}", "0xAbC", "ethereum"), "https://sepolia.etherscan.io/address/0xAbC");
  assert.equal(explorerAddressUrl("https://nile.tronscan.org/#/transaction/{{tx_id}}", "TXyz", "tron"), "https://nile.tronscan.org/#/address/TXyz");
  assert.equal(explorerAddressUrl("https://testnet.xrpl.org/transactions/{{tx_id}}", "rAbc", "xrpl"), "https://testnet.xrpl.org/accounts/rAbc");
  assert.equal(explorerAddressUrl("https://mempool.space/signet/tx/{{tx_id}}", "tb1q", "bitcoin"), "https://mempool.space/signet/address/tb1q");
  assert.equal(explorerAddressUrl("https://solscan.io/tx/{{tx_id}}?cluster=devnet", "So1", "solana"), "https://solscan.io/account/So1?cluster=devnet");
  for (const [template, address] of [
    ["http://etherscan.io/tx/{{tx_id}}", "0x1"],
    ["https://user:pw@etherscan.io/tx/{{tx_id}}", "0x1"],
    ["https://etherscan.io/tx/", "0x1"],
    ["https://example.org/receipt/{{tx_id}}", "0x1"],
    ["https://etherscan.io/tx/{{tx_id}}", ""],
    [null, "0x1"],
  ] as const) {
    assert.equal(explorerAddressUrl(template, address, "ethereum"), null, `${template} ${address}`);
  }
  assert.equal(explorerAddressUrl("https://etherscan.io/tx/{{tx_id}}", "a/b?c", "ethereum"), "https://etherscan.io/address/a%2Fb%3Fc");
});

test("identities and block positions preserve resource keys and exact integers", () => {
  assert.equal(chainRecordId({ pk: "network-id", label: "Ethereum" }), "network-id");
  assert.equal(chainRecordId("network-id"), "network-id");
  assert.equal(chainRecordId(null), "");
  assert.equal(chainPosition("9007199254740993"), "9,007,199,254,740,993");
  assert.equal(chainPosition(9007199254740993), "—");
  assert.equal(chainPosition(null), "—");
});

test("each asset whose treasury top-ups are not counted gets one plain line and what to do", () => {
  const reasons = ["family_off", "history_incomplete", "history_unproven", "over_the_cap", "catching_up"];
  const assets = reasons.map((reason, index) => ({ id: `a${index}-${reason}`, symbol: `S${index}`, state: "active" }));
  const notes = fundingNotes(assets.map((asset, index) => ({ chain_asset_id: asset.id, reason: reasons[index] })), assets, "xrpl");
  assert.equal(notes.length, reasons.length);
  for (const note of notes) {
    assert.match(note.text, /^S\d top-ups .*counted/, note.text);
    assert.doesNotMatch(`${note.text} ${note.tip}`, /family_off|history_incomplete|history_unproven|over_the_cap|catching_up/, "no reason code on screen");
    assert.ok(note.tip.length > 0, note.text);
  }
  const of = (reason: string) => notes.find((note) => note.key.endsWith(reason))!;
  // No command re-walks a completed walk: the tip says what is true and promises nothing.
  assert.match(of("history_unproven").tip, /^The node's history cannot prove the treasury's starting balance/);
  assert.doesNotMatch(of("history_unproven").tip, /XRPL_HISTORY_FLOOR_LEDGER|re-walk|history-resume/);
  assert.match(of("history_incomplete").tip, /history-resume/);
  // Only what needs a person is a warning, and it comes first.
  assert.deepEqual(notes.filter((note) => note.warn).map((note) => note.key), [of("history_unproven").key, of("over_the_cap").key]);
  assert.deepEqual(notes.slice(0, 2).map((note) => note.warn), [true, true]);
});

test("a funding line names its asset, skips an inactive one, and never hides an unknown reason", () => {
  const funding = [
    { chain_asset_id: "quarantined", reason: "history_incomplete" },
    { chain_asset_id: "0123456789abcdef", reason: "family_off" },
    { chain_asset_id: "held", reason: "some_new_reason" },
  ];
  const notes = fundingNotes(funding, [
    { id: "quarantined", symbol: "OLD", state: "quarantined" },
    { id: "quarantined", symbol: "OLD" },
    { id: "held", symbol: "USDT" },
  ], "ethereum");
  assert.deepEqual(notes.map((note) => [note.text, note.warn]), [
    ["USDT top-ups to the treasury are not counted.", true],
    ["Asset 01234567 top-ups to the treasury are not counted.", false],
  ]);
  assert.match(notes[0].tip, /'some_new_reason'/);
  assert.deepEqual(fundingNotes([], [], "ethereum"), []);
});

test("a treasury history the network cannot prove is never sent to history-resume", () => {
  const funding = [{ chain_asset_id: "sol", reason: "history_incomplete" }];
  const assets = [{ id: "sol", symbol: "SOL", state: "active" }];
  // The enrollment pass fails an uncertifiable treasury again, so the history is never read.
  assert.deepEqual(fundingNotes(funding, assets, "solana", "history_main_wallet_uncertifiable"), [{
    key: "sol",
    text: "SOL top-ups to the treasury are not counted.",
    tip: "This network cannot prove the treasury's history, so a top-up stays on chain without raising the balance.",
    warn: false,
  }]);
  for (const failure of ["history_enrollment_failed", null, undefined]) {
    const [note] = fundingNotes(funding, assets, "solana", failure);
    assert.equal(note.text, "SOL top-ups are not counted until the treasury's history is read.", String(failure));
    assert.match(note.tip, /history-resume/, String(failure));
  }
  // The code decides only history_incomplete's line.
  const [unproven] = fundingNotes([{ chain_asset_id: "xrp", reason: "history_unproven" }], [{ id: "xrp", symbol: "XRP" }], "xrpl", "history_main_wallet_uncertifiable");
  assert.equal(unproven.warn, true);
  assert.match(unproven.text, /does not reach its first ledger/);
});

test("the network page does not offer history-resume for every failure", () => {
  const page = readFileSync(new URL("./NetworkDetail.vue", import.meta.url), "utf8");
  assert.equal(/history-resume/.test(page), false, "NetworkDetail.vue hard-codes the history-resume advice");
  assert.ok(/treasuryHistoryFailure\(history\.value\?\.failure_code\)/.test(page), "the history line does not read the failure code");
  assert.ok(/fundingNotes\([^;]*history\.value\?\.failure_code\)\)/.test(page), "the funding lines do not read the failure code");
});

test("a failed treasury history says history-resume only where it can help", () => {
  assert.deepEqual(treasuryHistoryFailure(HISTORY_UNCERTIFIABLE), {
    text: "This network cannot prove the treasury's history, so top-ups to the treasury are not counted.",
    alert: false,
  });
  assert.equal(HISTORY_UNCERTIFIABLE, "history_main_wallet_uncertifiable");
  for (const code of ["history_enrollment_failed", "history_backfill_attempts_exhausted", "", null, undefined]) {
    assert.deepEqual(treasuryHistoryFailure(code), { text: "Treasury history failed. Run history-resume to retry.", alert: true }, String(code));
  }
});

test("a family that cannot count top-ups says what, if anything, would let it", () => {
  const tip = (chainCode: unknown) => fundingNotes([{ chain_asset_id: "a", reason: "family_off" }], [], chainCode)[0].tip;
  // EVM history cannot prove a treasury complete; elsewhere the treasury itself does not qualify.
  for (const chainCode of ["ethereum", "bsc", "polygon", null]) assert.match(tip(chainCode), /^Nothing to fix/, String(chainCode));
  assert.match(tip("bitcoin"), /segwit or taproot treasury bound to the payout signer/);
  for (const chainCode of ["tron", "xrpl", "solana"]) assert.match(tip(chainCode), /payout signer's own address/, chainCode);
  assert.doesNotMatch(tip("bitcoin"), /Nothing to fix/);
});
