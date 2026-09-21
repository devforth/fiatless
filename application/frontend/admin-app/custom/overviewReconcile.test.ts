import assert from "node:assert/strict";
import test from "node:test";

import { overviewUsd, reconcile, treasuryExplorerUrl, unattributedShare } from "./overviewReconcile.js";
import type { Rate } from "./rates.js";

// The real numbers from the incident this function exists for: on 2026-09-16 a
// Bitcoin treasury held 137,497 satoshi on chain while the ledger reported 0,
// because ownership is attributed by sweep link and the links had been purged.
const CHAIN = "0.00137497";
const SETTLED = { historyComplete: true, historySyncStatus: "completed" };

test("agreement prints the figure and says nothing", () => {
  const got = reconcile({
    treasury: { confirmedAmount: CHAIN, ...SETTLED },
    ledger: { confirmed: CHAIN },
  });
  assert.equal(got.headline, CHAIN);
  assert.equal(got.demoted, false);
  assert.equal(got.shortfall, null);
  assert.equal(got.compared, true);
  // No tick, no "reconciled". A green mark reads identically whether the
  // comparison ran or was skipped, so a passed check is reported by silence.
  assert.equal(got.reason, null);
});

test("a ledger that runs higher is unswept float, not an alarm", () => {
  const got = reconcile({
    treasury: { confirmedAmount: CHAIN, ...SETTLED },
    ledger: { confirmed: "0.005" },
  });
  assert.equal(got.headline, CHAIN);
  assert.equal(got.demoted, false);
  assert.equal(got.shortfall, null);
  assert.equal(got.reason, null);
});

test("a treasury that runs higher names the shortfall and demotes the figure", () => {
  const got = reconcile({
    treasury: { confirmedAmount: CHAIN, ...SETTLED },
    ledger: { confirmed: "0" },
  });
  // Both numbers survive. Neither is preferred, averaged, or hidden.
  assert.equal(got.headline, CHAIN);
  assert.equal(got.shortfall, CHAIN);
  assert.equal(got.demoted, true);
  assert.equal(got.withheld, false);
  assert.match(String(got.reason), /the ledger does not own/);
});

test("the shortfall is exact, not a rounded difference", () => {
  const got = reconcile({
    treasury: { confirmedAmount: "1.00000001", ...SETTLED },
    ledger: { confirmed: "1" },
  });
  // One satoshi. A float subtraction here yields 1.0000000000287557e-8 and the
  // page would print a shortfall that does not exist in any ledger.
  assert.equal(got.shortfall, "0.00000001");
});

test("an errored ledger is unknown, never zero and never agreement", () => {
  const got = reconcile({
    treasury: { confirmedAmount: CHAIN, ...SETTLED },
    ledger: { error: "504" },
  });
  assert.equal(got.compared, false);
  assert.equal(got.shortfall, null);
  assert.equal(got.demoted, true);
  assert.match(String(got.reason), /could not compare/);
  // The failure must not read like the agreement case above, which is silent.
  assert.notEqual(got.reason, null);
});

test("an unfinished treasury history withholds the amount entirely", () => {
  const got = reconcile({
    treasury: {
      confirmedAmount: CHAIN,
      historyComplete: false,
      historySyncStatus: "pending",
    },
    ledger: { confirmed: CHAIN },
  });
  // Not demoted, not footnoted: absent. A fragment of a history sums to a
  // number that looks exactly like a balance, and one such fragment once read
  // 32,000 TRX above the chain.
  assert.equal(got.withheld, true);
  assert.equal(got.headline, null);
  assert.match(String(got.reason), /history-resume/);
});

test("an unresolved treasury address withholds rather than reporting empty", () => {
  const got = reconcile({
    treasury: null,
    ledger: { confirmed: "0" },
  });
  assert.equal(got.withheld, true);
  assert.equal(got.headline, null);
  assert.match(String(got.reason), /not resolved/);
});

test("no effects yet is not a zero balance", () => {
  const got = reconcile({
    treasury: { confirmedAmount: null, ...SETTLED },
    ledger: { confirmed: "0" },
  });
  assert.equal(got.withheld, true);
  assert.equal(got.headline, null);
  assert.match(String(got.reason), /Nothing seen yet/);
});

test("the unattributed share follows the amount and never rounds it away", () => {
  // The whole treasury is unattributed: the incident this page exists for.
  assert.equal(unattributedShare("0.00137497", "0.00137497"), "100%");
  // 2,031.889039 of 2,061.889039 TRX — the Nile figure, 98.5%.
  assert.equal(unattributedShare("2061.889039", "2031.889039"), "98.5%");
  // A real shortfall that rounds below a tenth of a percent must NOT print as
  // "0%": on a ten-billion-token treasury that is millions of tokens, and a
  // printed zero beside a non-zero amount is the page contradicting itself.
  assert.equal(unattributedShare("10000000000", "1000"), "<0.1%");
  // Nothing unattributed prints nothing at all rather than "0%", which would
  // be a claim where silence is the truthful rendering.
  assert.equal(unattributedShare("1", "0"), "");
  // A zero treasury cannot have a share of anything.
  assert.equal(unattributedShare("0", "0"), "");
  // Garbage in is silence out, never a number.
  assert.equal(unattributedShare("not a number", "1"), "");
});

test("treasury explorer links keep their network and refuse unsafe templates", () => {
  assert.equal(treasuryExplorerUrl("https://mempool.space/signet/tx/{{tx_id}}", "tb1abc", "bitcoin"), "https://mempool.space/signet/address/tb1abc");
  assert.equal(treasuryExplorerUrl("https://nile.tronscan.org/#/transaction/{{tx_id}}", "TAbc", "tron"), "https://nile.tronscan.org/#/address/TAbc");
  assert.equal(treasuryExplorerUrl("https://solscan.io/tx/{{tx_id}}?cluster=devnet", "Abc", "solana"), "https://solscan.io/account/Abc?cluster=devnet");
  assert.equal(treasuryExplorerUrl("https://sepolia.etherscan.io/tx/{{tx_id}}", "0xabc", "ethereum"), "https://sepolia.etherscan.io/address/0xabc");
  for (const template of ["http://explorer.example/tx/{{tx_id}}", "https://user:pass@explorer.example/tx/{{tx_id}}", "javascript:alert(1)", "https://explorer.example/{{tx_id}}"])
    assert.equal(treasuryExplorerUrl(template, "0xabc", "ethereum"), null);
  assert.equal(treasuryExplorerUrl("https://etherscan.io/tx/{{tx_id}}", null, "ethereum"), null);
});

test("overview USD evidence remains exact and an expired rate loses eligibility", () => {
  const rate: Rate = { coin_id: 'coin', coin_code: 'coin', quote_currency: 'USD', price: '2.000000000000000001', status: 'fresh', source_count: 2, sources: ['one', 'two'], as_of: '2026-09-17T00:00:00Z', expires_at: '2026-09-17T00:01:00Z', usable_for_quote: true, observations: [] };
  const before = Date.parse('2026-09-17T00:00:30Z');
  assert.equal(overviewUsd('1000000000000000000', rate, before), '≈ $2,000,000,000,000,000,001 · rate fresh');
  assert.equal(overviewUsd('1', rate, before + 60000), '≈ $2 · rate stale, not eligible');
  assert.equal(overviewUsd('1', { ...rate, status: 'disputed' }, before), 'unvalued · rate disputed');
  assert.equal(overviewUsd('1', undefined, before), 'unvalued · no USD reference');
});
