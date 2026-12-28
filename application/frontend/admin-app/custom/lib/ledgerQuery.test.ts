import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { ADDRESS_ANNOTATIONS, ADDRESSES_UNRESOLVED, OWN_WALLET_ANNOTATION } from "../shared/addressDisplay.js";
import {
  DEFAULT_QUERY,
  LEDGER_HEADS,
  assetOptions,
  dropPill,
  ledgerFilters,
  ledgerSort,
  linkedQuery,
  listUrl,
  movementRow,
  networkOptions,
  paymentFacts,
  paymentRow,
  pillsOf,
  recordLinks,
  searchPatch,
  timeText,
  transactionView,
  windowOf,
  type LedgerKind,
  type LedgerQuery,
} from "./ledgerQuery.js";

const NOW = Date.parse("2026-11-21T12:04:00Z");
const NILE = "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb";
const query = (patch: Partial<LedgerQuery> = {}): LedgerQuery => ({ ...DEFAULT_QUERY, ...patch });
const NONE = { sender: false, recipient: false };
const BOTH = { sender: true, recipient: true };
const named = (filters: unknown): string[] =>
  JSON.stringify(filters)
    .match(/"(?:field|rightField)":"[a-z_]+"/g)
    ?.map((hit) => hit.split('"')[3]) ?? [];

test("each Payments filter maps to one AdminForth filter on the column it names", () => {
  assert.deepEqual(ledgerFilters("payments", query(), NONE, NOW), []);
  assert.deepEqual(
    ledgerFilters(
      "payments",
      query({ status: "confirming", network: NILE, asset: "USDT", q: " user-50_% " }),
      NONE,
      NOW,
    ),
    [
      { field: "state", operator: "eq", value: "confirming" },
      { field: "blockchain_id", operator: "eq", value: NILE },
      { field: "symbol", operator: "eq", value: "USDT" },
      { field: "customer", operator: "ilike", value: "user-50\\_\\%" },
    ],
  );
  // Payments search the customer only, whatever the viewer may read.
  assert.deepEqual(named(ledgerFilters("payments", query({ q: "T9yD14" }), BOTH, NOW)), ["customer"]);
});

test("the time filter is a window over the event time: today, 7 and 30 days, or whole UTC days", () => {
  assert.deepEqual(windowOf(query(), NOW), []);
  assert.deepEqual(windowOf(query({ when: "today" }), NOW), [
    { field: "event_time", operator: "gte", value: "2026-11-21T00:00:00.000Z" },
  ]);
  assert.deepEqual(windowOf(query({ when: "7" }), NOW), [
    { field: "event_time", operator: "gte", value: "2026-11-14T12:04:00.000Z" },
  ]);
  assert.deepEqual(windowOf(query({ when: "30" }), NOW), [
    { field: "event_time", operator: "gte", value: "2026-10-22T12:04:00.000Z" },
  ]);
  assert.deepEqual(windowOf(query({ when: "custom", from: "2026-11-01", to: "2026-11-02" }), NOW), [
    { field: "event_time", operator: "gte", value: "2026-11-01T00:00:00.000Z" },
    { field: "event_time", operator: "lt", value: "2026-11-03T00:00:00.000Z" },
  ]);
  // A half or an impossible day leaves that side open; the custom days count only once Custom is chosen.
  assert.deepEqual(windowOf(query({ when: "custom", from: "2026-02-30", to: "" }), NOW), []);
  assert.deepEqual(windowOf(query({ when: "any", from: "2026-11-01" }), NOW), []);
});

test("a Transactions search reads the hash and the IDs, and an address only with that address's key", () => {
  const search = (fields: { sender: boolean; recipient: boolean }) =>
    ledgerFilters("transactions", query({ q: "0x7e57" }), fields, NOW);
  assert.deepEqual(search(NONE), [
    {
      operator: "or",
      subFilters: [
        { field: "tx_hash", operator: "ilike", value: "0x7e57" },
        { field: "id", operator: "ilike", value: "0x7e57" },
      ],
    },
  ]);
  assert.deepEqual(named(search({ sender: true, recipient: false })), ["tx_hash", "id", "sender_address"]);
  assert.deepEqual(named(search(BOTH)), ["tx_hash", "id", "sender_address", "recipient_address"]);
});

test("no filter, search or sort of either list ever names a withheld column", () => {
  const withheld = ["sender_address", "recipient_address", "deposit_address"];
  const everything = query({
    q: "x",
    status: "reverted",
    network: NILE,
    asset: "BTC",
    when: "custom",
    from: "2026-11-01",
    to: "2026-11-02",
    scope: { chain_asset_id: "a", network_mode: "mainnet" },
  });
  for (const kind of ["payments", "transactions"] as const) {
    assert.deepEqual(
      named(ledgerFilters(kind, everything, NONE, NOW)).filter((field) => withheld.includes(field)),
      [],
      kind,
    );
    for (const head of LEDGER_HEADS[kind]) {
      if (!head.field) continue;
      for (const up of [true, false]) {
        assert.deepEqual(
          named(ledgerSort({ field: head.field, up })).filter((field) => withheld.includes(field)),
          [],
          `${kind} ${head.field}`,
        );
      }
    }
    assert.ok(
      LEDGER_HEADS[kind].every((head) => !head.field || !withheld.includes(head.field)),
      kind,
    );
  }
  // A sort the page does not offer falls back to newest first.
  assert.deepEqual(ledgerSort({ field: "sender_address", up: true })[0], { field: "event_time", direction: "desc" });
});

test("the heads sort Time, Customer, Network and Status on Payments, and Time, Network and Status on Transactions", () => {
  assert.deepEqual(
    LEDGER_HEADS.payments.map((head) => [head.label, head.field]),
    [
      ["Time", "event_time"],
      ["Customer", "customer"],
      ["Network", "blockchain_id"],
      ["Status", "state"],
      ["Amount", null],
    ],
  );
  assert.deepEqual(
    LEDGER_HEADS.transactions.map((head) => [head.label, head.field]),
    [
      ["Time", "event_time"],
      ["Network", "blockchain_id"],
      ["Counterparty", null],
      ["Status", "state"],
      ["Amount", null],
    ],
  );
  assert.deepEqual(ledgerSort({ field: "customer", up: true }), [
    { field: "customer", direction: "asc" },
    { field: "id", direction: "asc" },
  ]);
});

test("a link's filter__ query opens the list on that network, status and scope; anything else is dropped", () => {
  const raw = (value: unknown) => JSON.stringify(value);
  assert.deepEqual(
    linkedQuery(
      "transactions",
      {
        filter__blockchain_id__eq: raw(NILE),
        filter__network_mode__eq: raw("mainnet"),
        filter__state__eq: raw("confirmed"),
        filter__sender_address__eq: raw("T9yD"),
      },
      "testnet",
    ),
    query({
      network: NILE,
      status: "confirmed",
      scope: { network_mode: "mainnet" },
    }),
  );
  // The menu's link names this deployment's own mode, which the fence applies anyway: the list opens unfiltered.
  assert.deepEqual(linkedQuery("transactions", { filter__network_mode__eq: raw("testnet") }, "testnet"), query());
  assert.deepEqual(linkedQuery("transactions", { filter__network_mode__eq: raw("mainnet") }, "mainnet"), query());
  assert.deepEqual(
    linkedQuery("payments", { customer: "acme-42", network: NILE, filter__state__eq: raw("confirmed") }, "testnet"),
    query({ q: "acme-42", network: NILE }),
  );
  // View all is one deposit address exactly: acme-4's list never holds acme-42's payments. A customer the link names
  // beside it is neither a search nor the pill's name.
  const viewAll = linkedQuery("payments", { customer: "globex", network: NILE, deposit_wallet: "d-1" }, "testnet");
  assert.deepEqual(viewAll, query({ network: NILE, scope: { deposit_wallet_id: "d-1" } }));
  assert.deepEqual(ledgerFilters("payments", viewAll, NONE, NOW), [
    { field: "blockchain_id", operator: "eq", value: NILE },
    { field: "deposit_wallet_id", operator: "eq", value: "d-1" },
  ]);
  // A new search names another customer, so it drops that exact one; Transactions keeps its scope.
  assert.deepEqual(searchPatch("payments", "globex", { deposit_wallet_id: "d-1", chain_asset_id: "a" }), {
    q: "globex",
    scope: { chain_asset_id: "a" },
  });
  assert.deepEqual(searchPatch("transactions", "0xef", { treasury: "1" }), { q: "0xef" });
  // Each list reads only its own scope.
  assert.deepEqual(ledgerFilters("transactions", query({ scope: { deposit_wallet_id: "d-1" } }), NONE, NOW), []);
  assert.deepEqual(ledgerFilters("payments", query({ scope: { treasury: "1" } }), NONE, NOW), []);
  // Not JSON, not a string, a status the list has not, or a mode that is neither: ignored.
  assert.deepEqual(
    linkedQuery(
      "transactions",
      {
        filter__blockchain_id__eq: "not json",
        filter__state__eq: raw("lost"),
        filter__network_mode__eq: raw("devnet"),
      },
      "testnet",
    ),
    query(),
  );
  assert.deepEqual(linkedQuery("transactions", { filter__blockchain_id__eq: raw(7) }, "testnet"), query());
  // The scope is a filter of its own, kept until cleared.
  assert.deepEqual(
    ledgerFilters("transactions", query({ scope: { chain_asset_id: "a-1", network_mode: "mainnet" } }), NONE, NOW),
    [
      { field: "chain_asset_id", operator: "eq", value: "a-1" },
      { field: "network_mode", operator: "eq", value: "mainnet" },
    ],
  );
});

test("a list's filters round-trip through its URL, so a shared link or Back opens the same list", () => {
  const lists: [LedgerKind, LedgerQuery][] = [
    ["payments", query({ network: NILE, status: "confirmed", when: "custom", from: "2026-12-15", to: "2026-12-15" })],
    ["payments", query({ scope: { deposit_wallet_id: "d-1", chain_asset_id: "a-1" } })],
    ["payments", query({ asset: "USDT", when: "custom", from: "2026-12-09", to: "2026-12-15", q: "acme" })],
    ["transactions", query({ network: NILE, scope: { treasury: "1", chain_asset_id: "a-1" }, when: "7" })],
    ["transactions", query({ scope: { network_mode: "mainnet" }, status: "reverted" })],
    ["payouts", query({ network: NILE, status: "confirmed", sort: { field: "created_at", up: false }, when: "today" })],
    ["payouts", query({ asset: "USDT", scope: { chain_asset_id: "a-2" }, sort: { field: "created_at", up: false } })],
  ];
  for (const [kind, asked] of lists) {
    const url = listUrl(asked);
    assert.deepEqual(linkedQuery(kind, url, "testnet"), asked, `${kind} ${JSON.stringify(url)}`);
  }
  // A chart's mark: one day, one network, one status, exactly one asset.
  assert.deepEqual(listUrl(lists[3][1]), { treasury: "1", network: NILE, asset_id: "a-1", when: "7" });
  assert.deepEqual(listUrl(lists[0][1]), { network: NILE, day: "2026-12-15", status: "confirmed" });
  // The day after the last one PostgreSQL reads has five digits of a year: a range up to it has no end.
  const endless = linkedQuery("payments", { from: "2026-12-15", to: "9999-12-31" }, "testnet");
  assert.deepEqual(ledgerFilters("payments", endless, NONE, NOW), [
    { field: "event_time", operator: "gte", value: "2026-12-15T00:00:00.000Z" },
  ]);
  // A scope another list has not is no filter of this one; nor is a day that is no day.
  assert.deepEqual(linkedQuery("payouts", { treasury: "1", mode: "mainnet", day: "2026-02-30" }, "testnet").scope, {});
  assert.equal(linkedQuery("payments", { status: "reverted" }, "testnet").status, "all");
});

test("each filter set is a pill that names it, scope first, status last; removing one drops only it", () => {
  const names = {
    network: (id: string) => (id === NILE ? "Tron Nile" : ""),
    asset: (id: string) => (id === "a-1" ? "USDT" : ""),
    customer: (id: string) => (id === "d-1" ? "user_10482" : ""),
  };
  const asked = query({
    network: NILE,
    status: "confirmed",
    when: "custom",
    from: "2026-12-09",
    to: "2026-12-15",
    scope: { deposit_wallet_id: "d-1", chain_asset_id: "a-1" },
  });
  const pills = pillsOf("payments", asked, names);
  assert.deepEqual(
    pills.map((pill) => [pill.key, pill.text]),
    [
      ["customer", "user_10482"],
      ["network", "Tron Nile"],
      ["assetId", "USDT"],
      ["time", "9 Dec – 15 Dec 2026"],
      ["status", "Confirmed"],
    ],
  );
  assert.deepEqual(dropPill(asked, "customer").scope, { chain_asset_id: "a-1" });
  assert.equal(dropPill(asked, "network").network, "all");
  assert.deepEqual(
    [dropPill(asked, "time").when, dropPill(asked, "time").from, dropPill(asked, "time").to],
    ["any", "", ""],
  );
  assert.deepEqual(
    pillsOf(
      "transactions",
      query({ scope: { treasury: "1" }, when: "custom", from: "2026-12-15", to: "2026-12-15" }),
      names,
    ).map((pill) => pill.text),
    ["Treasury", "15 Dec 2026"],
  );
  assert.equal(timeText({ when: "custom", from: "2025-12-29", to: "2026-01-04" }), "29 Dec 2025 – 4 Jan 2026");
  assert.equal(timeText({ when: "custom", from: "", to: "2026-01-04" }), "Until 4 Jan 2026");
});

test("the treasury scope reads the treasury's wallets, and none while they are unread", () => {
  const asked = query({
    network: NILE,
    scope: { treasury: "1" },
    when: "custom",
    from: "2026-12-15",
    to: "2026-12-15",
  });
  assert.deepEqual(ledgerFilters("transactions", asked, NONE, NOW, { treasuryWallets: ["w-t1", "w-t2"] }), [
    { field: "blockchain_id", operator: "eq", value: NILE },
    { field: "event_time", operator: "gte", value: "2026-12-15T00:00:00.000Z" },
    { field: "event_time", operator: "lt", value: "2026-12-16T00:00:00.000Z" },
    { field: "wallet_id", operator: "in", value: ["w-t1", "w-t2"] },
  ]);
  assert.deepEqual(ledgerFilters("transactions", asked, NONE, NOW).at(-1), {
    field: "wallet_id",
    operator: "in",
    value: ["00000000-0000-0000-0000-000000000000"],
  });
});

const movement = (patch: Record<string, unknown>) => ({
  id: "w:a:t",
  state: "confirmed",
  wallet_amount: "0.31",
  symbol: "ETH",
  event_time: "2026-11-21T09:00:00Z",
  _chain_name: "Ethereum",
  _chain_network: "SEPOLIA",
  _chain_code: "ethereum",
  sender_address: "0xeadb000000000000000000000000000000d11c",
  recipient_address: "0x7e57c0de51822ab1e5a11add2e55f00dc0ffee42",
  ...patch,
});

test("a movement's counterparty is the other side: from on a credit, to on a debit, Ours for our own wallet", () => {
  const credit = movementRow(movement({}), BOTH, NOW);
  assert.deepEqual(
    [credit.direction, credit.party, credit.partyFull, credit.ours, credit.amount],
    ["from", "0xeadb…d11c", "0xeadb000000000000000000000000000000d11c", false, "+0.31 ETH"],
  );
  const ours = movementRow(
    movement({ wallet_amount: "-0.31", [ADDRESS_ANNOTATIONS.recipient_address]: "w-9" }),
    BOTH,
    NOW,
  );
  assert.deepEqual([ours.direction, ours.party, ours.ours, ours.amount], ["to", "0x7e57…ee42", true, "−0.31 ETH"]);
  // A lookup that failed claims nothing.
  assert.equal(
    movementRow(
      movement({
        wallet_amount: "-0.31",
        [ADDRESS_ANNOTATIONS.recipient_address]: "w-9",
        [ADDRESSES_UNRESOLVED]: true,
      }),
      BOTH,
      NOW,
    ).ours,
    false,
  );
  // A held payment sent away goes to a stranger's address, which its row says; what came in with it is no such thing.
  const held = (wallet_amount: string) => movementRow(movement({ wallet_amount, _held_payment: true }), BOTH, NOW).held;
  assert.deepEqual([held("-0.31"), held("0.31"), ours.held], [true, false, false]);
  assert.deepEqual(
    [credit.network, credit.chain, credit.ago, credit.status, credit.tone, credit.href],
    ["Ethereum Sepolia", "Ethereum", "3 h ago", "Confirmed", "good", "/resource/wallet_transactions/show/w%3Aa%3At"],
  );
});

test("a reverted or zero movement names no counterparty, so a token contract never reads as its recipient", () => {
  for (const patch of [
    { state: "reverted", wallet_amount: "0" },
    { state: "reverted", wallet_amount: "10" },
    { wallet_amount: "0.000" },
    { wallet_amount: null },
  ]) {
    const row = movementRow(movement(patch), BOTH, NOW);
    assert.deepEqual([row.direction, row.party, row.ours], ["", "—", false], JSON.stringify(patch));
  }
  const reverted = movementRow(movement({ state: "reverted", wallet_amount: "0" }), BOTH, NOW);
  assert.deepEqual(
    [reverted.amount, reverted.quiet, reverted.status, reverted.tone],
    ["0 ETH", true, "Reverted", "bad"],
  );
});

test("without the address key a counterparty reads Withheld and no direction; a Bitcoin credit has no single sender", () => {
  const withheld = movementRow(movement({ sender_address: undefined }), NONE, NOW);
  assert.deepEqual(
    [withheld.direction, withheld.party, withheld.partyFull, withheld.ours],
    ["", "Withheld", "", false],
  );
  // The key of the other side only: a debit's recipient key does not reveal a credit's sender.
  assert.equal(movementRow(movement({}), { sender: false, recipient: true }, NOW).party, "Withheld");
  const bitcoin = movementRow(
    movement({ _chain_code: "bitcoin", sender_address: null, wallet_amount: "0.0012", symbol: "BTC" }),
    BOTH,
    NOW,
  );
  assert.deepEqual([bitcoin.direction, bitcoin.party], ["", "Multiple inputs"]);
  assert.equal(movementRow(movement({ sender_address: "" }), BOTH, NOW).party, "Not recorded");
});

test("a payment row is its customer, network, status with counts and its amount in", () => {
  const row = paymentRow(
    {
      id: "w:a:t",
      customer: "user-50377",
      amount: "120",
      symbol: "USDT",
      state: "confirming",
      current_confirmation_count: 19,
      required_confirmation_count: 25,
      event_time: "2026-11-21T12:03:00Z",
      _chain_name: "Tron",
      _chain_network: "NILE",
    },
    NOW,
  );
  assert.deepEqual(
    [row.customer, row.network, row.chain, row.status, row.tone, row.icon, row.amount, row.ago],
    ["user-50377", "Tron Nile", "Tron", "Confirming 19/25", "ok", "clock", "+120 USDT", "1 min ago"],
  );
  // The exact moment, as the S ledger writes every one: in UTC, saying so.
  assert.equal(row.at, "21 Nov 2026, 12:03 UTC");
  // Its dollars at its own rate as it confirmed; unknown, never zero, without one.
  assert.equal(row.usd, "—");
  assert.equal(paymentRow({ amount: "120", _usd_rate: "0.9995" }, NOW).usd, "≈ $119");
});

test("a payment's facts: From and To with copy only under their keys, and its details as the chain reads them", () => {
  const record = {
    id: "w:a:t",
    deposit_wallet_id: "d-1",
    customer: "user-51960",
    state: "confirmed",
    current_confirmation_count: 40,
    required_confirmation_count: 6,
    tx_hash: "670da0aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa407f",
    block_position: "331811",
    confirmed_at: "2026-11-21T11:51:00Z",
    sender_address: "tb1pjhaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04ha",
    deposit_address: "tb1p3zaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaayhpq",
    _chain_code: "bitcoin",
  };
  const open = paymentFacts(record, { sender: true, deposit: true });
  assert.deepEqual(open.parties, [
    { label: "From", value: "tb1pjh…04ha", full: "tb1pjhaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa04ha" },
    { label: "To", value: "tb1p3z…yhpq", full: "tb1p3zaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaayhpq" },
  ]);
  assert.deepEqual(
    open.details.map((row) => [row.label, row.value]),
    [
      ["Hash", "670da0…407f"],
      ["Block", "331,811"],
      ["Confirmations", "6 of 6"],
      ["Confirmed", "21 Nov 2026, 11:51 UTC"],
    ],
  );
  assert.equal(open.details[0].copy, record.tx_hash);
  // Without the keys the parties read Withheld and offer nothing to copy; the hash stays.
  assert.deepEqual(
    paymentFacts(
      { ...record, sender_address: undefined, deposit_address: undefined },
      { sender: false, deposit: false },
    ).parties,
    [
      { label: "From", value: "Withheld", full: "" },
      { label: "To", value: "Withheld", full: "" },
    ],
  );
  // A confirming payment has no Confirmed time yet; a Bitcoin payment without a sender names its inputs.
  const confirming = paymentFacts(
    { ...record, state: "confirming", current_confirmation_count: 2, confirmed_at: null, sender_address: null },
    { sender: true, deposit: true },
  );
  assert.deepEqual(
    confirming.details.map((row) => row.label),
    ["Hash", "Block", "Confirmations"],
  );
  assert.equal(confirming.details[2].value, "2 of 6");
  assert.equal(confirming.parties[0].value, "Multiple inputs");
});

test("a transaction page names its parties under their keys, the fee in the network's coin under both, and copies its IDs", () => {
  const ALL = { from: true, to: true, own: true };
  const record = movement({
    id: "w-1:a-1:t-1",
    wallet_id: "w-1",
    chain_transaction_id: "t-1",
    wallet_amount: "-0.4",
    fee: "0.000021",
    _native_symbol: "ETH",
    tx_hash: "0xef82020000000000000000000000000000000000000000000000000000007945",
    block_position: "62480099",
    [OWN_WALLET_ANNOTATION]: "0xb5c07e57d00d1e4a8f3b6c9e2d5a7f1b3c4e6b5c",
  });
  // A debit left our wallet for the transaction's recipient.
  const view = transactionView(record, "wallet_transactions", ALL);
  assert.deepEqual(
    [view.title, view.amount, view.block, view.fee, view.credit, view.at],
    ["0xef82…7945", "−0.4 ETH", "62,480,099", "0.000021 ETH", false, "21 Nov 2026, 09:00 UTC"],
  );
  assert.deepEqual(view.parties, [
    { label: "From", value: "0xb5c0…6b5c", full: "0xb5c07e57d00d1e4a8f3b6c9e2d5a7f1b3c4e6b5c", ours: true },
    { label: "To", value: "0x7e57…ee42", full: record.recipient_address, ours: false },
  ]);
  const held = transactionView({ ...record, _held_payment: true }, "wallet_transactions", ALL).parties;
  assert.deepEqual(
    held.map((party) => party.held === true),
    [false, true],
  );
  assert.deepEqual(
    view.ids.map((fact) => [fact.label, fact.copy]),
    [
      ["Wallet ID", "w-1"],
      ["Movement ID", "w-1:a-1:t-1"],
      ["Record ID", "t-1"],
    ],
  );
  // The on-chain record arrives as AdminForth's { label, pk } on the show path.
  assert.equal(
    transactionView({ ...record, chain_transaction_id: { label: "Record", pk: "t-1" } }, "wallet_transactions", ALL)
      .ids[2].copy,
    "t-1",
  );
  // A credit came from the sender to our wallet, never to the transaction's recipient (a token's contract).
  const credit = transactionView(
    {
      ...record,
      wallet_amount: "120",
      symbol: "USDT",
      recipient_address: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
      [ADDRESS_ANNOTATIONS.sender_address]: "w-9",
    },
    "wallet_transactions",
    ALL,
  );
  assert.deepEqual(
    credit.parties.map((party) => [party.label, party.value, party.ours]),
    [
      ["From", "0xeadb…d11c", true],
      ["To", "0xb5c0…6b5c", true],
    ],
  );
  assert.equal(credit.credit, true);
  // Our own side needs the wallet address key; the other side its own key; the fee both sides'.
  const half = transactionView({ ...record, recipient_address: undefined }, "wallet_transactions", {
    from: true,
    to: false,
    own: false,
  });
  assert.deepEqual(
    half.parties.map((party) => [party.value, party.full, party.ours]),
    [
      ["Withheld", "", false],
      ["Withheld", "", false],
    ],
  );
  assert.equal(half.fee, "Withheld");
  assert.equal(
    transactionView({ ...record, [OWN_WALLET_ANNOTATION]: undefined }, "wallet_transactions", ALL).parties[0].value,
    "Not recorded",
  );
  assert.equal(transactionView({ ...record, fee: null }, "wallet_transactions", ALL).fee, null);
  // A zero movement has no side of its own: both are the transaction's.
  assert.deepEqual(
    transactionView({ ...record, wallet_amount: "0", state: "reverted" }, "wallet_transactions", ALL).parties.map(
      (party) => party.value,
    ),
    ["0xeadb…d11c", "0x7e57…ee42"],
  );
  // A payment by the same id: its To is the customer's deposit address, and it carries no fee.
  const payment = transactionView(
    { ...record, amount: "120", symbol: "USDT", deposit_address: "TCustomerSampLeNiLe7mNh4vPq2WzK9xR" },
    "payments",
    ALL,
  );
  assert.deepEqual(
    [payment.amount, payment.parties[1].value, payment.parties[1].ours, payment.fee, payment.credit],
    ["+120 USDT", "TCusto…K9xR", true, null, true],
  );
  assert.deepEqual(
    payment.ids.map((fact) => fact.label),
    ["Payment ID", "Record ID"],
  );
  assert.equal(transactionView({}, "wallet_transactions", ALL).title, "Transaction");
});

test("a record's customer, network and on-chain record are links only for a viewer who may open them", () => {
  const record = {
    id: "w:a:t",
    deposit_wallet_id: "d-1",
    blockchain_id: { label: "Tron (NILE)", pk: "n-1" },
    _explorer_tx_url: "https://nile.tronscan.org/#/transaction/ab",
  };
  assert.deepEqual(
    recordLinks(record, () => true),
    {
      customer: "/resource/deposit_wallets/show/d-1",
      network: "/resource/blockchains/show/n-1",
      record: "/resource/wallet_transactions/show/w%3Aa%3At",
      explorer: "https://nile.tronscan.org/#/transaction/ab",
    },
  );
  // A merchant holds payments and customers, never networks or Transactions; the explorer is outside, for anyone.
  const merchant = new Set(["payments:show", "deposit_wallets:show"]);
  assert.deepEqual(
    recordLinks(record, (key) => merchant.has(key)),
    {
      customer: "/resource/deposit_wallets/show/d-1",
      network: "",
      record: "",
      explorer: "https://nile.tronscan.org/#/transaction/ab",
    },
  );
  for (const key of ["deposit_wallets:show", "blockchains:show", "wallet_transactions:show"]) {
    const links = recordLinks(record, (asked) => asked !== key);
    assert.equal(Object.values(links).filter((href) => href === "").length, 1, key);
  }
  assert.deepEqual(
    recordLinks({}, () => true),
    { customer: "", network: "", record: "", explorer: "" },
  );
});

test("the network filter lists this mode's networks from the list's own dropdown, and the asset filter each symbol once", () => {
  const items = [
    { value: "b", label: "Tron (NILE)" },
    { value: "a", label: "Bitcoin (SIGNET)" },
    { value: "m", label: "Bitcoin (MAINNET)" },
    { value: "s", label: "BNB Smart Chain (TESTNET)" },
    { value: 7, label: "Odd (X)" },
    { value: "z", label: "No network" },
  ];
  assert.deepEqual(networkOptions(items, false), [
    { id: "a", label: "Bitcoin Signet", chain: "Bitcoin" },
    { id: "s", label: "BNB Smart Chain Testnet", chain: "BNB Smart Chain" },
    { id: "b", label: "Tron Nile", chain: "Tron" },
  ]);
  assert.deepEqual(networkOptions(items, true), [{ id: "m", label: "Bitcoin", chain: "Bitcoin" }]);
  assert.deepEqual(networkOptions(null, false), []);
  assert.deepEqual(assetOptions([{ symbol: "USDT" }, { symbol: "BTC" }, { symbol: "USDT" }, { symbol: "" }, {}]), [
    "BTC",
    "USDT",
  ]);
  // The labels parsed above are the blockchains resource's own.
  assert.match(
    readFileSync(new URL("../../src/resources/blockchains.ts", import.meta.url), "utf8"),
    /recordLabel: \(r\) => `\$\{r\.name\} \(\$\{r\.network\}\)`/,
  );
});
