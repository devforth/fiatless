import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  PAYOUT_FAILURE_CODES, PAYOUT_WAITING_CODES, PAYOUT_WAITING_REASONS, attemptsView, displayStatus, payoutDots, payoutMark, payoutSteps,
  withdrawalView,
} from "./withdrawalState.js";

test("exhausted attempts report the lane's absence proof without denying broadcasts", () => {
  const view = withdrawalView({ status: "failed", failure_code: "attempts_exhausted" });
  assert.equal(view.label, "Failed");
  assert.equal(view.tone, "negative");
  assert.equal(view.chainProof, "No chain payment recorded");
  assert.match(view.why, /holds were released/);
  assert.match(view.why, /will not retry automatically/);
  assert.doesNotMatch(view.why, /[Rr]e-arm|nothing was sent|still in the treasury/);
  assert.ok(!view.why.includes("attempts_exhausted"), "the raw code must not be the explanation");
});

test("an unknown send outcome is never reported as 'never broadcast'", () => {
  // The node never answered, so the bytes may be on chain; "not sent" would invite a second payout.
  const view = withdrawalView({ status: "failed", failure_code: "send_outcome_unknown" });
  assert.match(view.chainProof, /May be on chain/);
  assert.match(view.reason, /MAY be on chain/);
  assert.match(view.why, /Check chain inclusion before submitting another payout/);
});

test("a hash is evidence to inspect, not proof of chain inclusion", () => {
  const view = withdrawalView({
    status: "failed",
    failure_code: "attempts_exhausted",
    tx_hash: "0xabc",
  });
  assert.equal(view.chainProof, "Hash recorded — verify on chain");
  assert.equal(view.reason, "Failure has a hash · verify chain outcome");
  assert.match(view.why, /Check its chain outcome/);
  assert.doesNotMatch(view.why, /nothing was sent|released the payout/);
  assert.equal(withdrawalView({ status: "broadcast", tx_hash: "0xabc" }).chainProof, "Hash recorded — verify on chain");
  // Inclusion is proven: the pill says it, so no hedge sits under the hash.
  assert.equal(withdrawalView({ status: "confirmed", tx_hash: "0xabc" }).chainProof, "");
  assert.equal(withdrawalView({ status: "confirming", tx_hash: "0xabc" }).chainProof, "");
});

test("a failure code this console does not know is printed verbatim", () => {
  const view = withdrawalView({ status: "failed", failure_code: "some_new_code" });
  assert.equal(view.reason, "some_new_code");
  assert.match(view.why, /'some_new_code'/);
  assert.match(view.why, /No description/);
  assert.equal(view.chainProof, "No chain outcome recorded");
});

test("a confirmed payout reads as confirmed, and is the only positive tone", () => {
  assert.equal(withdrawalView({ status: "confirmed" }).label, "Confirmed");
  assert.equal(withdrawalView({ status: "confirmed" }).tone, "positive");
  const others = ["queued", "signing", "broadcast", "confirming", "failed", "reconciliation_required", "operator_attention"];
  for (const status of others) {
    assert.notEqual(withdrawalView({ status }).tone, "positive", status);
  }
  assert.equal(withdrawalView({ status: "broadcast" }).label, "Sent");
  // Nothing writes a cancelled payout and the lifecycle guard admits none, so it has no label of its own.
  assert.equal(withdrawalView({ status: "cancelled" }).label, "cancelled");
  assert.equal(withdrawalView({ status: "cancelled" }).chainProof, "");
});

test("an unrecognised status keeps its own spelling", () => {
  const view = withdrawalView({ status: "quarantined" });
  assert.equal(view.label, "quarantined");
  assert.notEqual(view.tone, "positive");
});

test("an open reorg case overrides the status the way the merchant API does", () => {
  assert.equal(displayStatus("confirmed", null), "confirmed");
  assert.equal(displayStatus("confirmed", undefined), "confirmed");
  assert.equal(displayStatus("confirmed", ""), "confirmed");
  assert.equal(displayStatus("confirmed", "resolved"), "confirmed", "a resolved case is not open");
  assert.equal(displayStatus("confirmed", "operator_attention"), "operator_attention");
  assert.equal(displayStatus("confirmed", "open"), "reconciliation_required");
  assert.equal(displayStatus("confirming", "reappeared"), "reconciliation_required");
  assert.equal(displayStatus("failed", "open"), "reconciliation_required");
  assert.equal(displayStatus(null, null), "");
});

test("a reorged payout never reads as confirmed", () => {
  const record = { status: "confirmed", tx_hash: "0xabc", _display_status: displayStatus("confirmed", "open") };
  const view = withdrawalView(record);
  assert.equal(view.label, "Reconciling");
  assert.notEqual(view.tone, "positive");
  assert.equal(view.reason, "Orphaned by a chain reorg");
  assert.ok(view.why.length > 0);
  const attention = withdrawalView({ ...record, _display_status: displayStatus("confirmed", "operator_attention") });
  assert.equal(attention.label, "Needs an operator");
  assert.equal(attention.tone, "negative");
  // The overlay outranks a failure reason: the pill and its line must agree.
  const failed = withdrawalView({ status: "failed", failure_code: "node_rejected", _display_status: "reconciliation_required" });
  assert.equal(failed.reason, "Orphaned by a chain reorg");
});

test("an error on a payout still in flight gets one neutral line, its cause in words, and the raw answer for Details", () => {
  const view = withdrawalView({ status: "queued", last_error: "rpc: connection reset" });
  assert.equal(view.reason, "An attempt recorded an error");
  assert.equal(view.why, "Node unreachable.");
  assert.equal(view.raw, "rpc: connection reset");
  assert.equal(withdrawalView({ status: "signing", last_error: "nonce gap at 41" }).why, "The network's node answered with an error.");
  assert.notEqual(view.tone, "negative");
  assert.equal(withdrawalView({ status: "confirmed", last_error: "old" }).reason, "", "a finished payout is not stuck");
  for (const code of ["treasury_reserve_insufficient", "treasury_rent_exempt_minimum_insufficient", "treasury_funds_insufficient"]) {
    const waiting = withdrawalView({ status: "queued", last_error: code });
    assert.equal(waiting.reason, "Waiting for treasury funds", code);
    assert.doesNotMatch(waiting.why, /treasury_/, "the code itself is not shown");
    assert.notEqual(waiting.tone, "negative", code);
  }
  const frozen = withdrawalView({ status: "queued", last_error: "project_account_frozen" });
  assert.equal(frozen.reason, "Waiting for a reorg to resolve");
  assert.doesNotMatch(frozen.why, /project_account_frozen/, "the code itself is not shown");
  assert.notEqual(frozen.tone, "negative");
  assert.equal(withdrawalView({ status: "failed", last_error: "old" }).reason, "");
});

test("a payout handed back with its attempt refunded reads as waiting, never as an error", () => {
  const waits: Record<string, string> = {
    network_fee_above_limit: "Waiting for the network fee to fall",
    fee_below_node_floor: "Waiting for the network fee to fall",
    rpc_estimate_failed: "Waiting for the node",
    reference_block_unavailable: "Waiting for the scanner's next block",
    blockhash_unavailable: "Waiting for the scanner's next block",
    destination_token_account_unknown: "Waiting for the node",
    trust_line_unavailable: "Waiting for the node",
    send_outcome_unknown: "Waiting for the node",
    node_not_ready: "Waiting for the node",
    validated_ledger_unchanged: "Waiting for the node",
    canonical_checkpoint_unavailable: "Waiting for the scanner",
    signing_interrupted: "Waiting to sign again",
    treasury_nonce_drift: "Waiting for the treasury's nonce",
  };
  for (const [code, reason] of Object.entries(waits)) {
    const view = withdrawalView({ status: "queued", last_error: code, last_error_at: "2026-11-17T00:00:00Z" });
    assert.equal(view.reason, reason, code);
    assert.match(view.why, /No attempt was spent and nothing was charged\./, code);
    assert.match(view.why, /docs\/runbooks\/lane-backlog-alerts\.md/, code);
    assert.ok(!view.why.includes(code), `${code}: the code itself is shown`);
    assert.notEqual(view.tone, "negative", code);
    assert.equal(withdrawalView({ status: "signing", last_error: code }).reason, "", `${code}: a claim's stale code`);
  }
  assert.match(withdrawalView({ status: "queued", last_error: "network_fee_above_limit" }).why, /PayoutsOverTheFeeLimit/);
});

test("a held token's other payouts wait for the fee, though the lane wrote nothing on them", () => {
  const view = withdrawalView({ status: "queued", last_error: null, _fee_limit_held: true });
  assert.equal(view.reason, "Waiting for the network fee to fall");
  assert.match(view.why, /PayoutsOverTheFeeLimit/);
  assert.notEqual(view.tone, "negative");
  // The hold is read live; a code the payout recorded before it is older.
  for (const code of ["rpc_estimate_failed", "treasury_funds_insufficient", "a node error"]) {
    assert.equal(withdrawalView({ status: "queued", last_error: code, _fee_limit_held: true }).reason,
      "Waiting for the network fee to fall", code);
  }
  assert.equal(withdrawalView({ status: "queued", _fee_limit_held: false }).reason, "");
  assert.equal(withdrawalView({ status: "signing", _fee_limit_held: true }).reason, "", "a claimed payout");
  assert.equal(withdrawalView({ status: "failed", failure_code: "attempts_exhausted", _fee_limit_held: true }).reason,
    "Gave up after all retries");
});

test("a payout claimed after waiting no longer reads as waiting", () => {
  // The claim keeps last_error, so the code outlives the wait.
  for (const status of ["signing", "broadcast", "confirming"]) {
    for (const code of ["treasury_reserve_insufficient", "treasury_rent_exempt_minimum_insufficient", "treasury_funds_insufficient"]) {
      const view = withdrawalView({ status, last_error: code });
      assert.equal(view.reason, "", `${status} ${code}`);
      assert.equal(view.why, "", `${status} ${code}`);
    }
  }
  assert.equal(withdrawalView({ status: "queued", last_error: "toString" }).reason, "An attempt recorded an error");
});

test("attempts read as a fraction and flag the exhausted case", () => {
  assert.deepEqual(attemptsView({ attempt_count: 3, max_attempts: 10 }), {
    text: "3 / 10",
    exhausted: false,
  });
  assert.deepEqual(attemptsView({ attempt_count: 10, max_attempts: 10 }), {
    text: "10 / 10",
    exhausted: true,
  });
  // A missing ceiling is not zero: "3 / 0" would claim no attempt was ever allowed.
  assert.deepEqual(attemptsView({ attempt_count: 3 }), { text: "—", exhausted: false });
  assert.deepEqual(attemptsView({}), { text: "—", exhausted: false });
});

test("every described failure has a one-line reason that fits under the pill", () => {
  const codes = [
    "attempts_exhausted", "insufficient_balance", "signing_failed",
    "rejected_before_send", "node_rejected", "protocol_execution_failed",
    "send_outcome_unknown", "unsigned_claim_lease_expired",
    "reconciliation_lease_expired", "network_not_wired", "nonce_consumed_elsewhere", "failed_by_operator",
    "token_refuses_the_treasury", "token_refuses_the_transfer", "node_refuses_the_transfer",
    "destination_account_below_reserve", "destination_account_not_found", "destination_tag_required",
    "destination_refuses_the_sender", "coins_spent_elsewhere", "amount_below_dust_limit",
    "trust_line_is_frozen_by_the_issuer", "trust_line_is_frozen_by_this_deployment", "holder_is_not_authorized_by_the_issuer",
    "trust_line_limit_leaves_no_room", "issuer_is_not_approved", "asset_is_not_an_xrpl_issued_currency", "issuer_global_freeze",
    "issuer_transfer_fee_unsupported", "issuer_blocks_rippling", "rejected_by_operator", "payout_failed",
  ];
  assert.deepEqual([...PAYOUT_FAILURE_CODES].sort(), [...codes].sort());
  for (const code of codes) {
    const view = withdrawalView({ status: "failed", failure_code: code });
    assert.ok(view.reason.length > 0, `${code} has no reason`);
    assert.ok(view.why.length > 0, `${code} has no sentence`);
    assert.ok(!view.reason.includes(code), `${code}: the reason must not be the raw code`);
    // About one line of a list column at 12px.
    assert.ok(view.reason.length <= 48, `${code}: "${view.reason}" is ${view.reason.length}`);
  }
});

test("a payout refused in its dry run reads as unsent, names who refused it, and says what lifts it", () => {
  const view = (code: string) => withdrawalView({ status: "failed", failure_code: code });
  const treasury = view("token_refuses_the_treasury");
  assert.equal(treasury.reason, "Token refuses the treasury · funds untouched");
  assert.match(treasury.why, /refuses every transfer from the treasury/);
  assert.match(treasury.why, /Settle it with the issuer/);
  const transfer = view("token_refuses_the_transfer");
  assert.equal(transfer.reason, "Token refuses this transfer · funds untouched");
  assert.match(transfer.why, /refuses this destination or amount/);
  assert.match(transfer.why, /Check the destination/);
  const node = view("node_refuses_the_transfer");
  assert.equal(node.reason, "Node refused its dry run · funds untouched");
  assert.match(node.why, /The server log names the node's answer \("the node refuses a payout"\)/);
  for (const refused of [treasury, transfer, node]) {
    assert.equal(refused.chainProof, "Never broadcast");
    assert.match(refused.why, /never signed and paid no fee/);
    assert.equal(refused.tone, "negative");
  }
});

// Round 30's merge: XRPL's four destination refusals read as their raw codes.
test("a payout the XRPL node refused for its destination reads as unsent and says what the destination needs", () => {
  const view = (code: string) => withdrawalView({ status: "failed", failure_code: code });
  const needs: Record<string, RegExp> = {
    destination_account_below_reserve: /must carry at least the network's base reserve/,
    destination_account_not_found: /does not exist, and only an XRP payment of at least the network's base reserve opens one/,
    destination_tag_required: /only payments that carry a destination tag/,
    destination_refuses_the_sender: /only from senders it has authorized/,
  };
  for (const [code, cause] of Object.entries(needs)) {
    const refused = view(code);
    assert.match(refused.why, cause, code);
    assert.match(refused.why, /never signed and paid no fee/, code);
    assert.match(refused.reason, /· funds untouched$/, code);
    assert.equal(refused.chainProof, "Never broadcast", code);
    assert.equal(refused.tone, "negative", code);
  }
});

test("a payout waiting on the scanner's blocks says the scanner, not the node", () => {
  const solana = withdrawalView({ status: "queued", last_error: "blockhash_unavailable" });
  assert.match(solana.why, /signs under a block the scanner has read/);
  assert.match(solana.why, /ScannerBehindHead/);
  assert.doesNotMatch(solana.why, /node did not answer/);
  const tron = withdrawalView({ status: "queued", last_error: "reference_block_unavailable" });
  assert.match(tron.why, /the newest block the scanner has read/);
  assert.match(tron.why, /or the node did not answer/);
});

test("XRPL's set-aside sequence case and Bitcoin's refused send each say what holds them and what ends it", () => {
  const sequence = withdrawalView({ status: "queued", last_error: "xrpl_sequence_used_unseen" });
  assert.equal(sequence.reason, "Set aside for an operator");
  assert.match(sequence.why, /keeps its holds and is not sent again/);
  assert.match(sequence.why, /closes the payout's case with Resolve in Cases/);
  assert.ok(!sequence.why.includes("xrpl_sequence_used_unseen"), "the code itself is shown");
  const refused = withdrawalView({ status: "queued", last_error: "node_rejected" });
  assert.equal(refused.reason, "Node refused its send · sending again");
  assert.match(refused.why, /that attempt was spent/);
  assert.match(refused.why, /keeps the coins it signed, since those bytes may still be mined/);
  assert.notEqual(refused.tone, "negative");
  // A failed payout keeps its failure's line.
  assert.equal(withdrawalView({ status: "failed", failure_code: "node_rejected", last_error: "node_rejected" }).reason,
    "Node refused the transaction");
  assert.ok(PAYOUT_WAITING_CODES.includes("xrpl_sequence_used_unseen") && PAYOUT_WAITING_CODES.includes("node_rejected"));
});

// The backend generates the list (TestDocsFactsMatchTheCode); a code missing here would show as an error.
test("every code the backend says a queued payout waits on has a waiting line", () => {
  const facts = JSON.parse(readFileSync(new URL("../../../backend/api/facts.json", import.meta.url), "utf8"));
  const codes: unknown = facts.payout_waiting_codes;
  assert.ok(Array.isArray(codes) && codes.length > 0, "facts.json lists no payout_waiting_codes");
  for (const code of codes) {
    assert.ok(PAYOUT_WAITING_CODES.includes(code), `no waiting line for ${code}`);
    const view = withdrawalView({ status: "queued", last_error: code });
    assert.ok(view.reason && view.why && !view.reason.includes(code), `${code} reads as ${view.reason}`);
  }
});

// The spec's PayoutWaitingReason is what getPayout can answer: each value reads in plain words on the payout page.
test("every reason the merchant API gives a queued payout has plain words, and outranks the lane's last code", () => {
  const spec = readFileSync(new URL("../../../backend/api/fiatless-v1.yaml", import.meta.url), "utf8");
  const block = spec.slice(spec.indexOf("    PayoutWaitingReason:"), spec.indexOf("    Payout:\n"));
  const reasons = [...block.matchAll(/^        - ([a-z_]+)$/gm)].map((match) => match[1]);
  assert.ok(reasons.length >= 7, `read ${reasons.length} waiting reasons from the spec`);
  assert.deepEqual([...PAYOUT_WAITING_REASONS].sort(), [...reasons].sort());
  for (const reason of reasons) {
    const view = withdrawalView({ status: "queued", _waiting_reason: reason, last_error: "rpc_estimate_failed" });
    assert.ok(view.reason && view.why && !view.reason.includes(reason), `${reason} reads as ${view.reason}`);
    assert.equal(payoutMark({ status: "queued", _waiting_reason: reason }).reason, view.reason);
  }
  // Owner, 11-25: a payout an outside send already paid sat as "Queued" with no word why.
  const held = withdrawalView({ status: "queued", _waiting_reason: "needs_operator" });
  assert.equal(held.reason, "Waiting for an operator");
  assert.match(held.why, /sent outside Fiatless already paid this amount to this address/);
  // Read once the payout moved on, a stale reason says nothing.
  assert.equal(withdrawalView({ status: "signing", _waiting_reason: "needs_operator" }).reason, "");
});

// Read live beside the payout: while an operator holds every send, that is why a queued one waits, whatever it recorded.
test("a held send outranks every other reason a queued payout waits", () => {
  const held = withdrawalView({ status: "queued", _sends_held: true, _waiting_reason: "needs_operator", last_error: "rpc_estimate_failed" });
  assert.equal(held.reason, "Sends are on hold");
  assert.match(held.why, /release them on the Payouts page/);
  assert.equal(withdrawalView({ status: "queued", _sends_held: false, _waiting_reason: "needs_operator" }).reason,
    "Waiting for an operator");
  assert.equal(withdrawalView({ status: "queued", _sends_held: "true" }).reason, "", "only the boolean holds");
});

test("a row with nothing wrong says nothing", () => {
  const view = withdrawalView({ status: "confirmed", tx_hash: "0xabc" });
  assert.equal(view.why, "");
  assert.equal(view.reason, "");
});

const states = (record: Record<string, unknown>) =>
  payoutSteps(record).map((step) => `${step.label}:${step.state}`);

test("the steps follow the status, and a confirmed payout completes every one", () => {
  assert.deepEqual(states({ status: "queued" }), [
    "Queued:current", "Signing:todo", "Sent:todo", "Confirming:todo", "Confirmed:todo",
  ]);
  assert.deepEqual(states({ status: "broadcast", tx_hash: "0xabc" }), [
    "Queued:done", "Signing:done", "Sent:current", "Confirming:todo", "Confirmed:todo",
  ]);
  assert.deepEqual(states({ status: "confirmed", tx_hash: "0xabc" }), [
    "Queued:done", "Signing:done", "Sent:done", "Confirming:done", "Confirmed:done",
  ]);
});

test("a stopped payout shows only the steps its record proves, then where it stopped", () => {
  assert.deepEqual(states({ status: "failed", failure_code: "signing_failed" }), ["Queued:done", "Failed:stopped"]);
  assert.deepEqual(
    states({ status: "failed", failure_code: "send_outcome_unknown", broadcast_at: "2026-09-22T10:00:00Z" }),
    ["Queued:done", "Signing:done", "Sent:done", "Failed:stopped"],
  );
  // A reorg case: never "Confirmed:done" while the case is open.
  assert.deepEqual(
    states({ status: "confirmed", tx_hash: "0xabc", _display_status: "reconciliation_required" }),
    ["Queued:done", "Signing:done", "Sent:done", "Reconciling:stopped"],
  );
  assert.deepEqual(states({ status: "quarantined" }), ["Queued:done", "quarantined:stopped"]);
});

test("the payout page offers Fail payout only to the door's key, Top up only where the route says the viewer may", async () => {
  const { readFileSync } = await import("node:fs");
  const page = readFileSync(new URL("./WithdrawalDetail.vue", import.meta.url), "utf8");
  assert.match(page, /const mayFail = computed\(\(\) => can\(core\.adminUser, FAIL_PAYOUT_DOOR\)\);/);
  assert.match(page, /<FailPayout v-if="mayFail && \(offersFailPayout\(record\) \|\| setAside\)"/);
  // Fail payout also ends one that waits for an operator.
  assert.match(page, /const setAside = computed\(\(\) => record\.value\?\.status === "queued" && waitingReason\.value === "needs_operator"\);/);
  // Send anyway only where an outside transfer holds the payout, named beside it with its case, as its door reads them.
  assert.match(page, /heldBy\.value = Array\.isArray\(body\?\.held_by\) \? body\.held_by : \[\];/);
  assert.match(page, /<p v-for="held in heldBy" :key="held\.incident_id" [^>]*>\s*<span class="s-muted">Held by<\/span>\s*<CopyValue :value="held\.tx_hash" :shown="shortAddress\(held\.tx_hash\)" what="transaction hash" \/>\s*<span class="s-muted">on \{\{ row\.network \}\}<\/span>\s*<RouterLink to="\/cases\?tab=treasury" class="s-link">Its case<\/RouterLink>\s*<\/p>\s*<FailPayout /);
  assert.match(page, /<ReasonDoor v-if="heldBy\.length && can\(core\.adminUser, RELEASE_PAYOUT_DOOR\)"/);
  assert.equal(page.match(/label="Send anyway"/g)?.length, 1, "Send anyway drawn twice");
  // can_top_up is the shortfall route's own answer (the treasury.receive key); without it the page names who to ask.
  assert.match(page, /canTopUp\.value = body\?\.can_top_up === true;/);
  assert.match(page, /if \(!canTopUp\.value \|\| !short\.value\) return "";/);
  assert.match(page, /<RouterLink v-if="shortfall && topUpHref" :to="topUpHref" class="s-btn s-btn-primary">Top up<\/RouterLink>/);
  assert.match(page, /<p v-else-if="shortfall" class="s-muted m-0">\{\{ ASK_TO_TOP_UP \}\}<\/p>/);
  // A withheld destination is never on the page: the row's toFull is null without the field key.
  assert.match(page, /const canReadDestination = computed\(\(\) => can\(core\.adminUser, "field:withdrawals\.destination_address"\)\);/);
});

const mark = (record: Record<string, unknown>) => {
  const { word, tone, icon, reason } = payoutMark(record);
  return `${word}/${tone}/${icon}/${reason}`;
};

test("a payout's S mark: grey on its way, green confirmed, amber when it waits or reorgs, red when it failed", () => {
  assert.equal(mark({ status: "queued" }), "Queued/ok/clock/");
  assert.equal(mark({ status: "signing" }), "Signing/ok/clock/");
  assert.equal(mark({ status: "broadcast", tx_hash: "0xabc" }), "Sent/ok/clock/");
  assert.equal(mark({ status: "confirming", tx_hash: "0xabc" }), "Confirming/ok/clock/");
  assert.equal(mark({ status: "confirmed", tx_hash: "0xabc" }), "Confirmed/good/check/");
  // A waiting payout keeps its step word and takes the attention colour, with why it waits.
  assert.equal(mark({ status: "queued", last_error: "treasury_funds_insufficient" }), "Queued/warn/warning/Waiting for treasury funds");
  assert.equal(mark({ status: "queued", _fee_limit_held: true }), "Queued/warn/warning/Waiting for the network fee to fall");
  assert.equal(mark({ status: "queued", last_error: "rpc: reset" }), "Queued/warn/warning/An attempt recorded an error");
  assert.equal(mark({ status: "failed", failure_code: "token_refuses_the_transfer" }),
    "Failed/bad/cross/Token refuses this transfer · funds untouched");
  // An open reorg case outranks the column, the way the merchant API reads it.
  assert.equal(mark({ status: "confirmed", tx_hash: "0xabc", _display_status: "reconciliation_required" }),
    "Reconciling/warn/warning/Orphaned by a chain reorg");
  assert.equal(mark({ status: "confirmed", tx_hash: "0xabc", _display_status: "operator_attention" }),
    "Needs an operator/bad/warning/Orphaned by a chain reorg");
  assert.equal(mark({ status: "quarantined" }), "quarantined/ok/clock/");
});

test("the payout's dots: done, the step it is at, then to do; a stopped payout ends at where it stopped", () => {
  const dots = (record: Record<string, unknown>) => payoutDots(record).map((step) => `${step.label}:${step.state}`).join(" ");
  assert.equal(dots({ status: "queued" }), "Queued:now Signing:todo Sent:todo Confirming:todo Confirmed:todo");
  assert.equal(dots({ status: "confirmed", tx_hash: "0xabc" }), "Queued:done Signing:done Sent:done Confirming:done Confirmed:done");
  assert.equal(dots({ status: "failed", failure_code: "signing_failed" }), "Queued:done Failed:now");
  assert.equal(dots({ status: "confirmed", tx_hash: "0xabc", _display_status: "reconciliation_required" }),
    "Queued:done Signing:done Sent:done Reconciling:now");
});
