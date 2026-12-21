import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction, BeforeDataSourceRequestFunction } from "adminforth";
import reorgs from "./outbound_canonical_reorg_cases.js";
import reconciliation from "./outbound_reconciliation_cases.js";
import withdrawals, { MOVE_KIND_SQL, annotateMoveKinds } from "./withdrawals.js";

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
  const statements: string[] = [];
  const adminforth = {
    resource: (name: string) => {
      if (name === "withdrawals") {
        return {
          dataConnector: {
            client: {
              query: async (sql: string) => {
                statements.push(sql);
                return sql.includes("outbound_canonical_reorg_cases") ? evidence() : { rows: [] };
              },
            },
          },
        };
      }
      return { list: async () => [] };
    },
  };
  return { adminforth, statements };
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

test("an open reorg case overrides the status on the list and on the detail, and block and fee ride along", async () => {
  for (const phase of ["list", "show"] as const) {
    const rows: Row[] = [
      { id: "w-reorged", status: "confirmed", chain_asset_id: "a" },
      { id: "w-attention", status: "confirmed", chain_asset_id: "a" },
      { id: "w-plain", status: "confirmed", chain_asset_id: "a" },
    ];
    const { adminforth, statements } = adminforthWith(async () => ({
      rows: [
        { withdrawal_id: "w-reorged", open_case_status: "open", block: "812", fee: "0.000021" },
        { withdrawal_id: "w-attention", open_case_status: "operator_attention", block: null, fee: null },
        { withdrawal_id: "w-plain", open_case_status: null, block: "9", fee: "1" },
      ],
    }));
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(
      rows.map((row) => row._display_status),
      ["reconciliation_required", "operator_attention", "confirmed"],
      phase,
    );
    assert.equal(rows[0]._block, "812");
    assert.equal(rows[0]._fee, "0.000021");
    assert.equal(rows[1]._block, null);
    // The case is picked as external_api.go picks it: same network and asset, not resolved, newest generation.
    const sql = statements.find((statement) => statement.includes("outbound_canonical_reorg_cases")) ?? "";
    for (const clause of [
      "reorg_case.withdrawal_id = w.id",
      "reorg_case.blockchain_id = w.blockchain_id",
      "reorg_case.chain_asset_id = w.chain_asset_id",
      "reorg_case.status <> 'resolved'",
      "ORDER BY reorg_case.generation DESC, reorg_case.created_at DESC, reorg_case.id DESC",
    ]) {
      assert.ok(sql.includes(clause), `${phase}: the case read lost "${clause}"`);
    }
  }
});

test("a queued payout of a token held over its fee limit is marked from the token's one hold row", async () => {
  for (const phase of ["list", "show"] as const) {
    const rows: Row[] = [
      { id: "w-held", status: "queued", chain_asset_id: "a" },
      { id: "w-free", status: "queued", chain_asset_id: "b" },
    ];
    const statements: string[] = [];
    const adminforth = consoleWith(async (sql) => {
      statements.push(sql);
      return { rows: sql.includes("outbound_fee_limit_holds") ? [{ withdrawal_id: "w-held" }] : [] };
    });
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(
      rows.map((row) => row._fee_limit_held),
      [true, false],
      phase,
    );
    // Read as the merchant API reads it (repositories/external_api.go): the payout's network and asset, a live hold.
    const sql = statements.find((statement) => statement.includes("outbound_fee_limit_holds")) ?? "";
    for (const clause of [
      "w.status = 'queued'",
      "held.blockchain_id = w.blockchain_id",
      "held.chain_asset_id = w.chain_asset_id",
      "held.held_until > clock_timestamp()",
    ]) {
      assert.ok(sql.includes(clause), `${phase}: the hold read lost "${clause}"`);
    }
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

test("an unreadable headroom row leaves the payout's status and the fee-limit hold", async () => {
  const rows: Row[] = [{ id: "w1", status: "queued", chain_asset_id: "a" }];
  const adminforth = consoleWith(async (sql) => {
    if (sql.includes("treasury_payout_headroom"))
      throw new Error("permission denied for table treasury_payout_headroom");
    if (sql.includes("outbound_fee_limit_holds")) return { rows: [{ withdrawal_id: "w1" }] };
    return {
      rows: sql.includes("outbound_canonical_reorg_cases") ? [{ withdrawal_id: "w1", open_case_status: null }] : [],
    };
  });
  const errors: unknown[] = [];
  const original = console.error;
  console.error = (...args: unknown[]) => errors.push(args);
  try {
    assert.deepEqual(await run("list", rows, adminforth), { ok: true });
  } finally {
    console.error = original;
  }
  assert.equal(rows[0]._display_status, "queued");
  assert.equal(rows[0]._fee_limit_held, true);
  assert.equal(rows[0]._treasury_short, undefined);
  assert.equal(errors.length, 1);
});

test("an unreadable hold leaves the payout's status and only drops the waiting line", async () => {
  const rows: Row[] = [{ id: "w1", status: "queued", chain_asset_id: "a" }];
  const adminforth = consoleWith(async (sql) => {
    if (sql.includes("outbound_fee_limit_holds"))
      throw new Error("permission denied for table outbound_fee_limit_holds");
    return {
      rows: sql.includes("outbound_canonical_reorg_cases") ? [{ withdrawal_id: "w1", open_case_status: null }] : [],
    };
  });
  const errors: unknown[] = [];
  const original = console.error;
  console.error = (...args: unknown[]) => errors.push(args);
  try {
    assert.deepEqual(await run("list", rows, adminforth), { ok: true });
  } finally {
    console.error = original;
  }
  assert.equal(rows[0]._display_status, "queued");
  assert.equal(rows[0]._fee_limit_held, undefined);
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

test("an unreadable reorg case fails the read instead of showing the raw status", async () => {
  const { adminforth } = adminforthWith(async () => {
    throw new Error("permission denied for table outbound_canonical_reorg_cases");
  });
  const rows: Row[] = [{ id: "w1", status: "confirmed" }];
  const errors: unknown[] = [];
  const original = console.error;
  console.error = (...args: unknown[]) => errors.push(args);
  try {
    const result = await run("list", rows, adminforth);
    assert.equal(result.ok, false);
    // The DB message names a table: it goes to the log, never to the browser.
    assert.equal((result as { error?: string }).error, "Payout status is unavailable");
  } finally {
    console.error = original;
  }
  assert.equal(errors.length, 1);
  assert.equal(rows[0]._display_status, undefined);
});

// Cases' "Sweep" tag: a case resource names its withdrawal's kind when it is an internal move, and fails closed.
test("a case of a sweep or a gas top-up carries its kind; a payout's carries none, and an unread kind refuses the page", async () => {
  const cases: Row[] = [
    { id: "c1", withdrawal_id: { pk: "w-sweep", label: "w-sweep" } },
    { id: "c2", withdrawal_id: "w-top-up" },
    { id: "c3", withdrawal_id: "w-payout" },
    { id: "c4", withdrawal_id: null },
  ];
  let asked: unknown[] = [];
  const kinds = consoleWith(async (sql: string, ...params: unknown[]) => {
    assert.equal(sql, MOVE_KIND_SQL);
    asked = params;
    return {
      rows: [
        { withdrawal_id: "w-sweep", kind: "sweep" },
        { withdrawal_id: "w-top-up", kind: "gas_top_up" },
      ],
    };
  });
  assert.deepEqual(await annotateMoveKinds({ response: cases, adminforth: kinds } as never), { ok: true });
  assert.deepEqual(
    cases.map((row) => row._move_kind),
    ["sweep", "gas_top_up", null, null],
  );
  assert.deepEqual(asked, [[["w-sweep", "w-top-up", "w-payout"]]], "each withdrawal once, none for a case without one");
  assert.match(MOVE_KIND_SQL, /AND w\.kind <> 'payout'/);
  for (const resource of [reconciliation, reorgs]) {
    for (const phase of ["list", "show"] as const)
      assert.equal(resource.hooks?.[phase]?.afterDatasourceResponse, annotateMoveKinds);
  }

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
