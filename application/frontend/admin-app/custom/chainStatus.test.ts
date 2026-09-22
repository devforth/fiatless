import assert from "node:assert/strict";
import test from "node:test";
import {
  chainAge,
  chainPosition,
  chainRecordId,
  chainScannerState,
  explorerAddressUrl,
  networkHeadline,
  networkStatus,
  sweepingLabel,
  sweepPolicyText,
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
