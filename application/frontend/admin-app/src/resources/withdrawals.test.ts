import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction, BeforeDataSourceRequestFunction } from "adminforth";
import reconciliation from "./outbound_reconciliation_cases.js";
import withdrawals, { EVIDENCE_SQL, MOVE_KIND_SQL, annotateMoveKinds } from "./withdrawals.js";

test("the list and a payout's page read payouts alone, whatever the request filters on", async () => {
  const fence = { field: "kind", operator: "eq", value: "payout" };
  for (const phase of ["list", "show"] as const) {
    const hook = withdrawals.hooks?.[phase]?.beforeDatasourceRequest as BeforeDataSourceRequestFunction;
    for (const filters of [
      undefined,
      [{ field: "id", operator: "eq", value: "a-sweep" }],
      [{ field: "kind", operator: "eq", value: "sweep" }],
      // One filter object, not a list: still ANDed with the fence.
      { operator: "or", subFilters: [{ field: "status", operator: "eq", value: "queued" }] },
    ]) {
      const query: Record<string, unknown> = { filters };
      assert.deepEqual(await hook({ query } as unknown as Parameters<typeof hook>[0]), { ok: true }, phase);
      const asked = Array.isArray(filters) ? filters : filters ? [filters] : [];
      assert.deepEqual(query.filters, [...asked, fence], `${phase} ${JSON.stringify(filters)}`);
    }
  }
});

type Row = Record<string, unknown>;

function adminforthWith(evidence: () => Promise<{ rows: Row[] }>) {
  const adminforth = {
    resource: (name: string) => {
      if (name === "withdrawals") {
        return {
          dataConnector: {
            client: {
              query: async (sql: string) => {
                return sql === EVIDENCE_SQL ? evidence() : { rows: [] };
              },
            },
          },
        };
      }
      return { list: async () => [] };
    },
  };
  return { adminforth };
}

// Every console read through query; other resources list nothing.
function consoleWith(query: (sql: string) => Promise<{ rows: Row[] }>) {
  return {
    resource: (name: string) =>
      name === "withdrawals" ? { dataConnector: { client: { query } } } : { list: async () => [] },
  };
}

const run = (phase: "list" | "show", rows: Row[], adminforth: unknown) => {
  const hook = withdrawals.hooks?.[phase]?.afterDatasourceResponse as AfterDataSourceResponseFunction;
  return hook({ response: rows, adminforth } as unknown as Parameters<typeof hook>[0]);
};

test("block and fee ride along on the list and on the detail", async () => {
  for (const phase of ["list", "show"] as const) {
    const rows: Row[] = [
      { id: "w-landed", status: "confirmed", chain_asset_id: "a" },
      { id: "w-queued", status: "queued", chain_asset_id: "a" },
    ];
    const { adminforth } = adminforthWith(async () => ({
      rows: [
        { withdrawal_id: "w-landed", block: "812", fee: "0.000021" },
        { withdrawal_id: "w-queued", block: null, fee: null },
      ],
    }));
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(
      rows.map((row) => `${row.status}/${row._block}/${row._fee}`),
      ["confirmed/812/0.000021", "queued/null/null"],
      phase,
    );
  }
});

test("a queued payout the treasury cannot fund is marked from its asset's one headroom row", async () => {
  for (const phase of ["list", "show"] as const) {
    const rows: Row[] = [
      { id: "w-short", status: "queued", chain_asset_id: "a" },
      { id: "w-funded", status: "queued", chain_asset_id: "a" },
    ];
    const statements: string[] = [];
    const adminforth = consoleWith(async (sql) => {
      statements.push(sql);
      return { rows: sql.includes("treasury_payout_headroom") ? [{ withdrawal_id: "w-short" }] : [] };
    });
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(
      rows.map((row) => row._treasury_short),
      [true, false],
      phase,
    );
    // Read as the merchant API reads it (sqlfrag.TreasuryShort): above fundable, within covered, a fresh row.
    const sql = statements.find((statement) => statement.includes("treasury_payout_headroom")) ?? "";
    for (const clause of [
      "w.kind = 'payout' AND w.status = 'queued'",
      "headroom.blockchain_id = w.blockchain_id",
      "headroom.chain_asset_id = w.chain_asset_id",
      "w.amount > headroom.fundable AND w.amount <= headroom.covered",
      "headroom.read_at > clock_timestamp() - interval '5 minutes'",
    ]) {
      assert.ok(sql.includes(clause), `${phase}: the headroom read lost "${clause}"`);
    }
  }
});

test("an unreadable headroom row leaves the payout's status and only drops the waiting line", async () => {
  const rows: Row[] = [{ id: "w1", status: "queued", chain_asset_id: "a" }];
  const adminforth = consoleWith(async (sql) => {
    if (sql.includes("treasury_payout_headroom"))
      throw new Error("permission denied for table treasury_payout_headroom");
    return { rows: [] };
  });
  const errors: unknown[] = [];
  const original = console.error;
  console.error = (...args: unknown[]) => errors.push(args);
  try {
    assert.deepEqual(await run("list", rows, adminforth), { ok: true });
  } finally {
    console.error = original;
  }
  assert.equal(rows[0].status, "queued");
  assert.equal(rows[0]._treasury_short, undefined);
  assert.equal(errors.length, 1);
});

test("a payout's fee is named in its network's own coin, whatever asset it pays", async () => {
  const rows: Row[] = [
    {
      id: "w-token",
      status: "confirmed",
      chain_asset_id: "usdt",
      blockchain_id: { label: "Tron (NILE)", pk: "n-tron" },
    },
    { id: "w-native", status: "confirmed", chain_asset_id: "eth", blockchain_id: "n-eth" },
    { id: "w-unknown", status: "queued", chain_asset_id: "x", blockchain_id: "n-gone" },
  ];
  const adminforth = consoleWith(async (sql) => {
    if (sql.includes("public.blockchains"))
      return {
        rows: [
          { id: "n-tron", symbol: "TRX" },
          { id: "n-eth", symbol: "ETH" },
        ],
      };
    if (sql.includes("chain_asset_symbols"))
      return {
        rows: [
          { id: "usdt", symbol: "USDT" },
          { id: "eth", symbol: "ETH" },
        ],
      };
    return { rows: [] };
  });
  assert.deepEqual(await run("list", rows, adminforth), { ok: true });
  assert.deepEqual(
    rows.map((row) => `${row._asset_symbol}/${row._fee_symbol}`),
    ["USDT/TRX", "ETH/ETH", "null/null"],
  );
});

test("the status filter offers only what a payout can reach", () => {
  // Nothing moves a payout to cancelled; the payout approval holds one as needs_approval.
  const status = withdrawals.columns.find((column) => column.name === "status");
  assert.deepEqual(
    status?.enum?.map((entry) => entry.value),
    ["needs_approval", "queued", "signing", "broadcast", "confirming", "confirmed", "failed"],
  );
});

test("an unreadable transaction fails the read instead of showing no block and no fee", async () => {
  const { adminforth } = adminforthWith(async () => {
    throw new Error("permission denied for table chain_transactions");
  });
  const rows: Row[] = [{ id: "w1", status: "confirmed" }];
  const errors: unknown[] = [];
  const original = console.error;
  console.error = (...args: unknown[]) => errors.push(args);
  try {
    const result = await run("list", rows, adminforth);
    assert.equal(result.ok, false);
    // The DB message names a table: it goes to the log, never to the browser.
    assert.equal((result as { error?: string }).error, "Payout transactions are unavailable");
  } finally {
    console.error = original;
  }
  assert.equal(errors.length, 1);
});

// Cases' "Sweep" tag: a case resource names its withdrawal's kind when it is an internal move, and fails closed.
test("a case of a sweep or a gas top-up carries its kind; a payout's carries none, and an unread kind refuses the page", async () => {
  const cases: Row[] = [
    { id: "c1", withdrawal_id: { pk: "w-sweep", label: "w-sweep" } },
    { id: "c2", withdrawal_id: "w-top-up" },
    { id: "c3", withdrawal_id: "w-payout" },
    { id: "c4", withdrawal_id: null },
    { id: "c5", withdrawal_id: "w-held" },
  ];
  let asked: unknown[] = [];
  const kinds = consoleWith(async (sql: string, ...params: unknown[]) => {
    assert.equal(sql, MOVE_KIND_SQL);
    asked = params;
    return {
      rows: [
        { withdrawal_id: "w-sweep", kind: "sweep" },
        { withdrawal_id: "w-top-up", kind: "gas_top_up", payment_hold_id: null },
        { withdrawal_id: "w-held", kind: "held_payment", payment_hold_id: "h-1" },
      ],
    };
  });
  assert.deepEqual(await annotateMoveKinds({ response: cases, adminforth: kinds } as never), { ok: true });
  assert.deepEqual(
    cases.map((row) => [row._move_kind, row._payment_hold_id]),
    [
      ["sweep", null],
      ["gas_top_up", null],
      [null, null],
      [null, null],
      ["held_payment", "h-1"],
    ],
  );
  assert.deepEqual(
    asked,
    [[["w-sweep", "w-top-up", "w-payout", "w-held"]]],
    "each withdrawal once, none for a case without one",
  );
  assert.match(MOVE_KIND_SQL, /AND w\.kind <> 'payout'/);
  for (const phase of ["list", "show"] as const)
    assert.equal(reconciliation.hooks?.[phase]?.afterDatasourceResponse, annotateMoveKinds);

  const original = console.error;
  console.error = () => {};
  try {
    const broken = consoleWith(async () => {
      throw new Error("permission denied for table withdrawals");
    });
    const answer = await annotateMoveKinds({
      response: [{ id: "c1", withdrawal_id: "w-sweep" }],
      adminforth: broken,
    } as never);
    assert.deepEqual(answer, { ok: false, error: "Case kinds are unavailable" });
  } finally {
    console.error = original;
  }
  const silent = consoleWith(async () => {
    throw new Error("must not be asked");
  });
  assert.deepEqual(
    await annotateMoveKinds({ response: [{ id: "c1", withdrawal_id: null }], adminforth: silent } as never),
    { ok: true },
    "a page of cases with no withdrawal asks nothing",
  );
});
