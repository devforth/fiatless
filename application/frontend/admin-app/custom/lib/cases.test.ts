import assert from "node:assert/strict";
import test from "node:test";

import { DOOR_GATED_PAGES } from "../../src/permissions.js";
import deposits from "../../src/resources/deposit_gaps.js";
import reconciliation from "../../src/resources/outbound_reconciliation_cases.js";
import {
  CASES_PAGE_KEYS,
  CLOSED_STATUSES,
  OPEN_STATUSES,
  caseTabsFor,
  gapRows,
  incidentRows,
  openCounts,
  payoutCaseRows,
  shortfallRows,
  shownRows,
  type CaseNetwork,
  type CaseRow,
} from "./cases.js";
import { RUNBOOK_BASE } from "../shared/runbooks.js";

const NOW = Date.parse("2026-11-21T12:04:00Z");
const BSC = "88304b08-99ad-494b-b5c8-08b21ae820ae";
const BTC = "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3";
const SOL = "b2a6f906-1619-47b5-9c02-97f03e35a0c3";
const NETWORKS = new Map<string, CaseNetwork>([
  [BSC, { name: "BNB Smart Chain Testnet", chain: "BNB Smart Chain" }],
  [BTC, { name: "Bitcoin Signet", chain: "Bitcoin" }],
]);
const viewer = (...permissions: string[]) => ({ permissions });
const ADMIN = viewer("*");
const OBSERVER = viewer(
  "outbound_reconciliation_cases:list",
  "deposit_gaps:list",
  "custom:balances.read",
  "withdrawals:list",
);
const PAYOUT = "8d2f41c6-7b3e-4a90-b5d1-63c0e9a7f214";
const facts = (row: CaseRow) => Object.fromEntries(row.facts.map((fact) => [fact.k, fact.v]));

const nonceCase = {
  id: "c1",
  status: "operator_attention",
  reason_code: "nonce_consumed_elsewhere",
  attention_reason_code: "nonce_consumed_elsewhere",
  blockchain_id: { label: "BNB Smart Chain (TESTNET)", pk: BSC },
  withdrawal_id: { label: PAYOUT, pk: PAYOUT },
  created_at: "2026-11-20T16:30:00Z",
  updated_at: "2026-11-21T12:02:00Z",
};
const payouts = new Map([[PAYOUT, { id: PAYOUT, external_id: "affiliate-204", amount: "0.12", _asset_symbol: "BNB" }]]);

test("a payout's case that needs a person links to the payout, whose page ends it; a sweep's is ended here", () => {
  const rowOf = (record: Record<string, unknown>, who: unknown = ADMIN) =>
    payoutCaseRows({ reconciliation: [record], payouts, networks: NETWORKS, viewer: who, now: NOW })[0];
  const runbook = { text: "What to do", href: `${RUNBOOK_BASE}/payouts#outboundreconciliationneedsanoperator` };
  const exhausted = {
    ...nonceCase,
    reason_code: "reconciliation_attempts_exhausted",
    attention_reason_code: "reconciliation_attempts_exhausted",
  };
  const held = rowOf(nonceCase);
  assert.equal(held.title, "affiliate-204");
  assert.equal(held.network, "BNB Smart Chain Testnet");
  assert.deepEqual([held.word, held.tone, held.amount, held.closed], ["Needs you", "warn", "−0.12 BNB", false]);
  assert.deepEqual(facts(held), {
    Reason: "Another transaction took its nonce",
    "Last check": "2 min ago",
    "Payout ID": "8d2f41…f214",
  });
  assert.equal(held.facts.find((fact) => fact.k === "Payout ID")?.copy, PAYOUT);
  for (const record of [nonceCase, exhausted]) {
    const row = rowOf(record);
    assert.equal(row.action?.door, "payout");
    assert.match((row.action as { href: string }).href, new RegExp(`/resource/withdrawals/show/${PAYOUT}$`));
    assert.deepEqual(row.link, runbook);
  }

  // A sweep or a gas top-up has no page of its own.
  for (const [_move_kind, tag] of [
    ["sweep", "Sweep"],
    ["gas_top_up", "Gas top-up"],
    ["held_payment", "Held payment"],
  ]) {
    const row = rowOf({ ...nonceCase, _move_kind });
    assert.equal(row.tag, tag);
    assert.deepEqual(row.action, { door: "end", id: PAYOUT, named: PAYOUT });
    assert.deepEqual(row.link, runbook);
  }
  // A held payment's send is ended by its own id, and named by the payment's, which the merchant knows.
  const HOLD = "b5b50000-0000-4000-8000-00000004ea01";
  const send = rowOf({ ...nonceCase, _move_kind: "held_payment", _payment_hold_id: HOLD });
  assert.deepEqual(send.action, { door: "end", id: PAYOUT, named: HOLD });
  assert.deepEqual([send.title, send.facts.at(-1)?.k, send.facts.at(-1)?.copy], ["b5b50000", "Held payment ID", HOLD]);
  // Who may not open the payout, or end one, reads the runbook.
  for (const row of [rowOf(nonceCase, OBSERVER), rowOf({ ...exhausted, _move_kind: "sweep" }, OBSERVER)]) {
    assert.equal(row.action, null);
    assert.deepEqual(row.link, runbook);
  }
  // A case still checking is automation's.
  for (const _move_kind of [undefined, "sweep"]) {
    assert.equal(rowOf({ ...exhausted, status: "running", _move_kind }).action, null);
  }
});

test("a payout case still checking needs nobody; a closed one says how it ended", () => {
  const rows = payoutCaseRows({
    reconciliation: [
      {
        ...nonceCase,
        id: "c2",
        status: "running",
        reason_code: "broadcast_outcome_unknown",
        attention_reason_code: null,
      },
      {
        ...nonceCase,
        id: "c3",
        status: "resolved",
        resolution_code: "observed_exact_transaction",
        resolved_at: "2026-11-16T12:04:00Z",
      },
      {
        ...nonceCase,
        id: "c4",
        status: "cancelled",
        resolution_code: "failed_by_operator",
        resolved_at: "2026-11-21T11:04:00Z",
      },
    ],
    payouts: new Map(),
    networks: NETWORKS,
    viewer: ADMIN,
    now: NOW,
  });
  const [checking, resolved, failed] = ["c2", "c3", "c4"].map((id) => rows.find((row) => row.record.id === id)!);
  assert.deepEqual([checking.word, checking.closed, checking.action, checking.link], ["Checking", false, null, null]);
  assert.equal(facts(checking).Reason, "Sent, not confirmed yet");
  // No payout read: the payout's own id, and no amount.
  assert.deepEqual([checking.title, checking.amount], ["Payout 8d2f41c6", "—"]);
  assert.deepEqual([resolved.word, resolved.closed, resolved.action], ["Resolved", true, null]);
  assert.deepEqual(facts(resolved), { Outcome: "Confirmed on chain", Closed: "5 d ago", "Payout ID": "8d2f41…f214" });
  assert.deepEqual([failed.word, failed.icon, failed.closed, failed.action], ["Failed", "failed", true, null]);
  // How each way a payout ends closes its case.
  for (const [resolution_code, word, outcome] of [
    ["failed_by_operator", "Failed", "Not paid"],
    ["paid_by_another_transaction", "Cancelled", "Another transaction paid it"],
    ["payout_ended", "Cancelled", "The payout ended by itself"],
    ["not_on_chain", "Cancelled", "Will not land"],
  ]) {
    const [row] = payoutCaseRows({
      reconciliation: [{ ...nonceCase, status: "cancelled", resolution_code }],
      payouts,
      networks: NETWORKS,
      viewer: ADMIN,
      now: NOW,
    });
    assert.deepEqual([row.word, facts(row).Outcome], [word, outcome], resolution_code);
  }
});

const shortfall = {
  network_id: BTC,
  asset_id: "a-btc",
  symbol: "BTC",
  queued: "0.0085",
  queued_count: 1,
  payable: "0.0081",
  shortfall: "0.0004",
};
const waiting = {
  id: "p-2291",
  blockchain_id: BTC,
  chain_asset_id: "a-btc",
  status: "queued",
  amount: "0.0085",
  external_id: "refund-2291",
  waiting_since: "2026-11-21T09:58:00Z",
  chain_name: "Bitcoin",
  network: "SIGNET",
};

test("a payout waiting for funds is Short for a payout, with Top up for whoever may receive and the payout one click away", () => {
  const [row] = shortfallRows({
    shortfalls: [shortfall],
    payouts: [waiting],
    networks: NETWORKS,
    canTopUp: true,
    coinOf: () => "btc",
    viewer: ADMIN,
    now: NOW,
  });
  assert.deepEqual(
    [row.title, row.word, row.amount, row.at, row.closed],
    ["Short for a payout", "Short", "0.0004 BTC", "2026-11-21T09:58:00Z", false],
  );
  assert.deepEqual(row.action, { door: "topup", href: `/admin/receive?coin=btc&network=${BTC}` });
  assert.deepEqual(facts(row), { Payout: "refund-2291", Needs: "0.0085 BTC", Ready: "0.0081 BTC" });
  assert.deepEqual(row.link, { text: "Open payout", href: "/admin/resource/withdrawals/show/p-2291" });
  assert.equal(row.ask, false);

  const [asked] = shortfallRows({
    shortfalls: [{ ...shortfall, queued_count: 3 }],
    payouts: [],
    networks: NETWORKS,
    canTopUp: false,
    coinOf: () => undefined,
    viewer: OBSERVER,
    now: NOW,
  });
  assert.deepEqual([asked.action, asked.ask, asked.link?.text], [null, true, "Open payouts"]);
  assert.equal(facts(asked).Payouts, "3");
});

const incident = {
  id: "i1",
  chain_name: "Ethereum",
  network: "SEPOLIA",
  blockchain_id: "eth-net",
  wallet_id: "w",
  chain_asset_id: "a",
  chain_transaction_id: "t",
  tx_hash: `0x9c41${"0".repeat(52)}decaf00d`,
  block: "9412143",
  symbol: "ETH",
  amount: "-0.05",
  kind: "outside_outflow",
  detected_at: "2026-11-21T11:29:00Z",
  acknowledged_at: null,
  acknowledged_by: null,
  reason: null,
};

test("a treasury spend from outside is Spent outside Fiatless: its transaction, its block, What to do, and Acknowledge for its key", () => {
  const [row] = incidentRows({
    incidents: [incident],
    networks: new Map(),
    viewer: viewer("custom:balances.read", "custom:treasury_incidents.acknowledge"),
    now: NOW,
  });
  assert.deepEqual(
    [row.title, row.network, row.word, row.amount],
    ["Spent outside Fiatless", "Ethereum Sepolia", "Needs you", "−0.05 ETH"],
  );
  assert.deepEqual(row.action, { door: "ack" });
  assert.deepEqual(facts(row), { Transaction: "0x9c41…f00d", Block: "9,412,143" });
  assert.equal(row.facts[0].copy, incident.tx_hash);
  assert.equal(row.link?.href, `${RUNBOOK_BASE}/payouts#treasuryoutflownotbythegateway`);

  const [observed] = incidentRows({ incidents: [incident], networks: new Map(), viewer: OBSERVER, now: NOW });
  assert.equal(observed.action, null);
  assert.equal(observed.link?.text, "What to do");

  const closed = { ...incident, acknowledged_at: "2026-11-14T12:04:00Z", reason: "Moved to the old deployment" };
  const [withheld] = incidentRows({ incidents: [closed], networks: new Map(), viewer: ADMIN, now: NOW });
  assert.deepEqual(
    [withheld.word, withheld.closed, withheld.action, withheld.link],
    ["Acknowledged", true, null, null],
  );
  assert.deepEqual(facts(withheld), { Reason: "Moved to the old deployment", By: "Withheld", Closed: "7 d ago" });
  assert.equal(
    facts(
      incidentRows({
        incidents: [{ ...closed, acknowledged_by: "ops@example.invalid" }],
        networks: new Map(),
        viewer: ADMIN,
        now: NOW,
      })[0],
    ).By,
    "ops@example.invalid",
  );
});

test("an incident of a kind this console does not know opens the general incidents section, not the leaked-seed steps", () => {
  const [row] = incidentRows({
    incidents: [{ ...incident, kind: "a_later_kind" }],
    networks: new Map(),
    viewer: OBSERVER,
    now: NOW,
  });
  assert.equal(row.title, "Treasury incident: a later kind");
  assert.equal(row.link?.href, `${RUNBOOK_BASE}/payouts#treasuryincidentsunacknowledged`);
});

const gap = {
  id: "g1",
  kind: "deposit_gap",
  status: "open",
  customer: "user-50377",
  blockchain_id: { label: "Tron (NILE)", pk: "nile" },
  symbol: "USDT",
  delta: "25",
  chain_balance: "395",
  ledger_balance: "370",
  position: "62480104",
  deposit_wallet_id: { label: "x", pk: "w1" },
  detected_at: "2026-11-21T08:50:00Z",
};
const ADDRESS = "TCustomerSampLeNiLe7mNh4vPq2WzK9xR";

test("the chain holds more: Credit for its key holder, the address only for the address key", () => {
  const read = { outflows: new Map(), addresses: new Map([["w1", ADDRESS]]), networks: new Map(), now: NOW };
  const [credit] = gapRows({ ...read, gaps: [gap], viewer: ADMIN });
  assert.deepEqual(
    [credit.title, credit.network, credit.word, credit.amount],
    ["user-50377", "Tron Nile", "Chain holds more", "+25 USDT"],
  );
  assert.deepEqual(credit.action, { door: "credit" });
  assert.equal(credit.link, null);
  assert.deepEqual(facts(credit), {
    "On chain": "395 USDT",
    "In the ledger": "370 USDT",
    "Read at block": "62,480,104",
    Address: "TCusto…K9xR",
  });
  assert.equal(credit.facts.find((fact) => fact.k === "Address")?.copy, ADDRESS);

  const [observed] = gapRows({ ...read, gaps: [gap], viewer: OBSERVER });
  assert.equal(observed.action, null);
  assert.equal(observed.link?.href, `${RUNBOOK_BASE}/deposits#depositgapsopen`);
  assert.equal(facts(observed).Address, "Withheld");
  assert.equal(observed.facts.find((fact) => fact.k === "Address")?.copy, undefined);
});

test("the ledger counts more: named by what moved the money, with its transaction and What to do, and no credit offered", () => {
  const less = {
    ...gap,
    id: "g2",
    kind: "ledger_above_chain",
    delta: "-0.2",
    symbol: "SOL",
    chain_balance: "1.3",
    ledger_balance: "1.5",
  };
  const named = (outflow: unknown) =>
    gapRows({
      gaps: [less],
      outflows: new Map([["g2", outflow as never]]),
      addresses: new Map(),
      networks: new Map(),
      viewer: ADMIN,
      now: NOW,
    })[0];
  const spent = named({
    kind: "spent_outside",
    tx_hash: "5spentSignature000000000000000000000000000000000000000000000000000000000000000000000",
    block: "420827883",
  });
  assert.deepEqual([spent.word, spent.amount, spent.action], ["Spent outside Fiatless", "−0.2 SOL", null]);
  assert.equal(facts(spent).Transaction, "5spent…0000");
  assert.equal(spent.link?.href, `${RUNBOOK_BASE}/deposits#ledgerabovechain`);
  assert.equal(named({ kind: "counted_twice", tx_hash: null }).word, "Counted twice");
  const unknown = named({ kind: "ledger_counts_more", tx_hash: null });
  assert.equal(unknown.word, "Ledger counts more");
  assert.equal(facts(unknown).Transaction, "Not recorded");
  // Not read (no show key, or the read failed): the alarm's own words, never a guess.
  assert.equal(named(undefined).word, "Ledger counts more");
  // The address's credits: the door takes one back, for its key holder alone and while the alarm is open.
  const credits = [{ id: "c1", amount: "0.2", tx_hash: null, at: null, gap_after: "0" }];
  const twice = { kind: "counted_twice", tx_hash: null, credits };
  assert.deepEqual(named(twice).action, { door: "reverse", excess: "0.2", lost: null, credits });
  assert.equal(facts(named(twice))["Left by the readings"], undefined);
  // What left the address by its readings is said, in the row and to the dialog.
  const lost = named({ ...twice, kind: "ledger_counts_more", lost: "0.05" });
  assert.deepEqual([lost.word, facts(lost)["Left by the readings"]], ["Ledger counts more", "0.05 SOL"]);
  assert.deepEqual(lost.action, { door: "reverse", excess: "0.2", lost: "0.05", credits });
  assert.equal(named(twice).link?.href, `${RUNBOOK_BASE}/deposits#ledgerabovechain`);
  const read = { outflows: new Map([["g2", twice as never]]), addresses: new Map(), networks: new Map(), now: NOW };
  assert.equal(gapRows({ ...read, gaps: [less], viewer: OBSERVER })[0].action, null);
  assert.equal(gapRows({ ...read, gaps: [{ ...less, status: "resolved" }], viewer: ADMIN })[0].action, null);
  // A gap the chain holds more in is credited, whatever was read beside it.
  assert.deepEqual(gapRows({ ...read, gaps: [{ ...gap, id: "g2" }], viewer: ADMIN })[0].action, { door: "credit" });
});

test("a closed gap: credited, resolved, or superseded (closed, never open)", () => {
  const credited = {
    ...gap,
    id: "g3",
    status: "credited",
    credit_reason: "Internal transfer the explorer shows",
    credited_by: "olena@example.invalid",
    closed_at: "2026-11-16T12:04:00Z",
  };
  const read = { outflows: new Map(), addresses: new Map(), networks: new Map(), now: NOW };
  const [withheld] = gapRows({ ...read, gaps: [credited], viewer: OBSERVER });
  assert.deepEqual([withheld.word, withheld.closed, withheld.action, withheld.link], ["Credited", true, null, null]);
  assert.deepEqual(facts(withheld), {
    Reason: "Internal transfer the explorer shows",
    By: "Withheld",
    Closed: "5 d ago",
  });
  // As the backend sends it to that viewer: no credited_by at all, and still "By: Withheld".
  const { credited_by: _, ...sent } = credited;
  assert.deepEqual(facts(gapRows({ ...read, gaps: [sent], viewer: OBSERVER })[0]), facts(withheld));
  assert.equal(
    facts(gapRows({ ...read, gaps: [{ ...sent, status: "resolved", credit_reason: null }], viewer: OBSERVER })[0]).By,
    undefined,
  );
  assert.equal(
    facts(gapRows({ ...read, gaps: [credited], viewer: viewer("deposit_gaps:list", "audit_events:list") })[0]).By,
    "olena@example.invalid",
  );
  const [superseded] = gapRows({ ...read, gaps: [{ ...credited, status: "superseded" }], viewer: ADMIN });
  assert.deepEqual([superseded.word, superseded.closed, superseded.action], ["Closed", true, null]);
});

// A sweep's or a gas top-up's case is a withdrawal's: in Payouts, its kind as a tag, its short id as its title, no amount
// (the payouts read leaves internal moves out) and no link to a payout's page.
test("a sweep's case waits among the payouts' with its kind as a tag, its end and the runbook", () => {
  const SWEEP = "5e0c7a1b-2d3f-4a5b-8c9d-0e1f2a3b4c5d";
  const sweepCase = { ...nonceCase, id: "c9", withdrawal_id: { label: SWEEP, pk: SWEEP }, _move_kind: "sweep" };
  const [held] = payoutCaseRows({
    reconciliation: [sweepCase],
    payouts,
    networks: NETWORKS,
    viewer: ADMIN,
    now: NOW,
  });
  assert.deepEqual(
    [held.tab, held.title, held.tag, held.amount, held.word, held.action],
    ["outgoing", "5e0c7a1b", "Sweep", "—", "Needs you", { door: "end", id: SWEEP, named: SWEEP }],
  );
  assert.deepEqual(held.link, {
    text: "What to do",
    href: `${RUNBOOK_BASE}/payouts#outboundreconciliationneedsanoperator`,
  });
  assert.deepEqual(facts(held), {
    Reason: "Another transaction took its nonce",
    "Last check": "2 min ago",
    "Sweep ID": "5e0c7a…4c5d",
  });
  const [topUp] = payoutCaseRows({
    reconciliation: [{ ...sweepCase, _move_kind: "gas_top_up" }],
    networks: NETWORKS,
    viewer: ADMIN,
    now: NOW,
    payouts,
  });
  assert.deepEqual([topUp.title, topUp.tag, facts(topUp)["Gas top-up ID"]], ["5e0c7a1b", "Gas top-up", "5e0c7a…4c5d"]);
  // A payout's case carries no tag; an unknown kind is no tag either.
  const [payout] = payoutCaseRows({
    reconciliation: [nonceCase],
    payouts,
    networks: NETWORKS,
    viewer: ADMIN,
    now: NOW,
  });
  assert.equal(payout.tag, null);
  const [odd] = payoutCaseRows({
    reconciliation: [{ ...nonceCase, _move_kind: "__proto__" }],
    payouts,
    networks: NETWORKS,
    viewer: ADMIN,
    now: NOW,
  });
  assert.deepEqual([odd.tag, odd.title], [null, "affiliate-204"]);
});

test("the page opens for the case lists' keys only; each tab for the keys its own reads need", () => {
  assert.deepEqual([...CASES_PAGE_KEYS], [...DOOR_GATED_PAGES["/cases"]]);
  const tabs = (...keys: string[]) => caseTabsFor(viewer(...keys)).map((tab) => tab.id);
  assert.deepEqual(tabs("*"), ["outgoing", "treasury", "gaps"]);
  // A merchant reads balances and payouts, but not one case list: no page, so no tab.
  assert.deepEqual(tabs("custom:balances.read", "withdrawals:list", "payments:list"), []);
  assert.deepEqual(tabs("deposit_gaps:list"), ["gaps"]);
  assert.deepEqual(tabs("deposit_gaps:list", "custom:balances.read"), ["treasury", "gaps"]);
  assert.deepEqual(tabs("outbound_reconciliation_cases:list"), ["outgoing"]);
});

test("every status a case list can hold is open or closed, never both", () => {
  const enumOf = (resource: unknown) =>
    (
      (resource as { columns: { name: string; enum?: { value: string }[] }[] }).columns.find(
        (column) => column.name === "status",
      )?.enum ?? []
    ).map((entry) => entry.value);
  for (const [id, resource] of [
    ["outbound_reconciliation_cases", reconciliation],
    ["deposit_gaps", deposits],
  ] as const) {
    const open: readonly string[] = OPEN_STATUSES[id],
      closed: readonly string[] = CLOSED_STATUSES[id];
    assert.deepEqual([...open, ...closed].sort(), enumOf(resource).sort(), id);
    assert.ok(
      open.every((status) => !closed.includes(status)),
      id,
    );
  }
});

test("a tab counts its open cases; the filters pick what the table shows", () => {
  const read = { outflows: new Map(), addresses: new Map(), networks: new Map(), now: NOW, viewer: ADMIN };
  const rows = [
    ...gapRows({ ...read, gaps: [gap, { ...gap, id: "g9", status: "credited", closed_at: "2026-11-20T12:04:00Z" }] }),
    ...incidentRows({ incidents: [incident], networks: new Map(), viewer: ADMIN, now: NOW }),
  ];
  assert.deepEqual(openCounts(rows), { outgoing: 0, treasury: 1, gaps: 1 });
  assert.deepEqual(
    shownRows(rows, "gaps", "open", "").map((row) => row.record.id),
    ["g1"],
  );
  assert.deepEqual(
    shownRows(rows, "gaps", "closed", "").map((row) => row.record.id),
    ["g9"],
  );
  assert.deepEqual(
    shownRows(rows, "gaps", "all", "").map((row) => row.record.id),
    ["g1", "g9"],
  );
  assert.deepEqual(shownRows(rows, "gaps", "all", "nile").length, 2);
  assert.deepEqual(shownRows(rows, "gaps", "all", SOL), []);
  assert.deepEqual(shownRows(rows, "treasury", "open", "").length, 1);
});
