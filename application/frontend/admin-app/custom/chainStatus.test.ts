import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import {
  chainAge,
  chainPosition,
  chainRecordId,
  chainScannerState,
  explorerAddressUrl,
  fundingNote,
  HISTORY_UNCERTIFIABLE,
  networkHeadline,
  networkStatus,
  sweepingLabel,
  sweepPolicyText,
  treasuryHistoryFailure,
  type ChainRow,
} from "./chainStatus.js";
import { formatConsoleDateTime } from "./consoleDate.js";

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

test("a treasury history the network cannot prove is a neutral badge, below everything the scanner says", () => {
  const unprovable = (checkpoint: ChainRow) => networkStatus(checkpoint, "failed", now, HISTORY_UNCERTIFIABLE);
  assert.deepEqual(unprovable(live), { label: "History not provable", tone: "neutral" });
  assert.deepEqual(unprovable({ ...live, scanner_lag: "2" }), { label: "2 blocks behind", tone: "warning" });
  assert.deepEqual(unprovable({ ...live, scanner_stale: true }), { label: "Not running", tone: "warning" });
  assert.deepEqual(unprovable({ ...live, halted_at: "2026-09-17T11:00:00Z" }), { label: "Halted", tone: "negative" });
  // Every other failure stays red.
  for (const code of ["history_enrollment_failed", "history_backfill_attempts_exhausted", "", null, undefined]) {
    assert.deepEqual(networkStatus(live, "failed", now, code), { label: "History failed", tone: "negative" }, String(code));
  }
  assert.deepEqual(networkStatus(live, "completed", now, HISTORY_UNCERTIFIABLE), { label: "Healthy", tone: "positive" });
  assert.deepEqual(networkHeadline(live, "failed", null, now, HISTORY_UNCERTIFIABLE), ["at head", "scanned 3 s ago", "history not provable"]);
  assert.deepEqual(networkHeadline(live, "failed", null, now, "history_enrollment_failed"), ["at head", "scanned 3 s ago", "history failed"]);
});

test("network status is one short label, in priority order", () => {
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

const waiting = (reason: string | null) => ({ counted: false, reason, counted_since: null });

test("each asset whose top-ups do not count by themselves gets one plain line and what to do", () => {
  const reasons = ["family_off", "needs_count", "history_incomplete", "history_unproven", "over_the_cap", "catching_up"];
  const notes = new Map(reasons.map((reason) => [reason, fundingNote("S", waiting(reason), "xrpl")]));
  for (const [reason, note] of notes) {
    assert.match(note.text, /^S top-ups /, reason);
    assert.doesNotMatch(`${note.text} ${note.tip}`, /family_off|needs_count|history_incomplete|history_unproven|over_the_cap|catching_up/, "no reason code on screen");
    assert.ok(note.tip.length > 0, reason);
  }
  // No command re-walks a completed walk: the first Count sets the starting balance instead.
  assert.match(notes.get("history_unproven")!.tip, /^The node's history cannot prove the treasury's starting balance, so the first Count sets it/);
  assert.doesNotMatch(notes.get("history_unproven")!.tip, /XRPL_HISTORY_FLOOR_LEDGER|re-walk|history-resume/);
  assert.equal(notes.get("needs_count")!.text, "S top-ups count by themselves after the first Count.");
  assert.match(notes.get("over_the_cap")!.tip, /A Count of the gap covers the backlog/);
  assert.match(notes.get("history_incomplete")!.tip, /history-resume/);
  // Only what needs a person is a warning.
  assert.deepEqual(reasons.filter((reason) => notes.get(reason)!.warn), ["needs_count", "history_unproven", "over_the_cap"]);
});

test("an asset counted by itself says since when, and an unknown reason is never hidden", () => {
  assert.deepEqual(fundingNote("TRX", { counted: true, reason: null, counted_since: "2026-09-24T10:05:00Z" }, "tron"), {
    text: `TRX top-ups count by themselves since ${formatConsoleDateTime("2026-09-24T10:05:00Z")}.`,
    tip: "Money sent to the treasury, or taken from it, outside Fiatless reaches the ledger as it confirms.",
    warn: false,
  });
  assert.equal(fundingNote("TRX", { counted: true, reason: null, counted_since: null }, "tron").text, "TRX top-ups count by themselves.");
  assert.deepEqual(fundingNote("USDT", waiting("some_new_reason"), "eip155"), {
    text: "USDT top-ups do not count by themselves.", tip: "No description for 'some_new_reason'.", warn: true,
  });
  assert.equal(fundingNote("USDT", waiting(null), "eip155").warn, true);
});

test("a treasury history the network cannot prove is never sent to history-resume", () => {
  // The enrollment pass fails an uncertifiable treasury again, so the history is never read: the first Count opens it.
  assert.deepEqual(fundingNote("SOL", waiting("history_incomplete"), "solana", "history_main_wallet_uncertifiable"), {
    text: "SOL top-ups count by themselves after the first Count.",
    tip: "This network cannot prove the treasury's history, so the first Count sets its starting balance.",
    warn: true,
  });
  for (const failure of ["history_enrollment_failed", null, undefined]) {
    const note = fundingNote("SOL", waiting("history_incomplete"), "solana", failure);
    assert.equal(note.text, "SOL top-ups count by themselves once the treasury's history is read.", String(failure));
    assert.match(note.tip, /history-resume/, String(failure));
  }
  // The code decides only history_incomplete's line.
  const unproven = fundingNote("XRP", waiting("history_unproven"), "xrpl", "history_main_wallet_uncertifiable");
  assert.equal(unproven.warn, true);
  assert.match(unproven.tip, /The node's history cannot prove/);
});

test("the network page does not offer history-resume for every failure", () => {
  const page = readFileSync(new URL("./NetworkDetail.vue", import.meta.url), "utf8");
  assert.equal(/history-resume/.test(page), false, "NetworkDetail.vue hard-codes the history-resume advice");
  assert.ok(/treasuryHistoryFailure\(history\.value\?\.failure_code\)/.test(page), "the history line does not read the failure code");
  assert.ok(/fundingNote\([^;]*history\.value\?\.failure_code\)/.test(page), "the funding lines do not read the failure code");
  assert.ok(/networkStatus\(checkpoint\.value, history\.value\?\.status, now\.value, history\.value\?\.failure_code\)/.test(page), "the badge does not read the failure code");
  assert.ok(/networkHeadline\(checkpoint\.value, history\.value\?\.status, rule\.value, now\.value, history\.value\?\.failure_code\)/.test(page), "the headline does not read the failure code");
  assert.ok(/:class="historyFailure\.alert \? 'text-consoleNegative' : 'text-consoleTextDim'"/.test(page), "a history that is not a failure is coloured as one");
  const list = readFileSync(new URL("./Blockchains.vue", import.meta.url), "utf8");
  assert.ok(/networkStatus\([^;]*, now\.value, history\?\.failure_code\)/.test(list), "the Networks list's badge does not read the failure code");
});

test("a failed treasury history says history-resume only where it can help", () => {
  assert.deepEqual(treasuryHistoryFailure(HISTORY_UNCERTIFIABLE), {
    text: "This network cannot prove the treasury's history, so the first Count sets its starting balance.",
    alert: false,
  });
  assert.equal(HISTORY_UNCERTIFIABLE, "history_main_wallet_uncertifiable");
  for (const code of ["history_enrollment_failed", "history_backfill_attempts_exhausted", "", null, undefined]) {
    assert.deepEqual(treasuryHistoryFailure(code), { text: "Treasury history failed. Run history-resume to retry.", alert: true }, String(code));
  }
});

test("a treasury that does not count top-ups by itself says what would let it", () => {
  const tip = (namespace: unknown) => fundingNote("A", waiting("family_off"), namespace).tip;
  // Every family is in the branch now, EVM included: family_off means the treasury itself does not qualify.
  for (const namespace of ["tron", "xrpl", "solana", "eip155"]) assert.match(tip(namespace), /payout signer's own address/, namespace);
  assert.match(tip("bip122"), /segwit or taproot treasury bound to the payout signer/);
  for (const namespace of ["bip122", "eip155", null, "cosmos"]) assert.match(tip(namespace), /shows as a gap to count by hand/, String(namespace));
  assert.equal(fundingNote("A", waiting("family_off"), "eip155").warn, false);
});
