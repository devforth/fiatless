import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction } from "adminforth";
import withdrawals from "./withdrawals.js";

type Row = Record<string, unknown>;

function adminforthWith(evidence: () => Promise<{ rows: Row[] }>) {
  const statements: string[] = [];
  const adminforth = {
    resource: (name: string) => {
      if (name === "withdrawals") {
        return { dataConnector: { client: { query: async (sql: string) => {
          statements.push(sql);
          return sql.includes("outbound_canonical_reorg_cases") ? evidence() : { rows: [] };
        } } } };
      }
      return { list: async () => [] };
    },
  };
  return { adminforth, statements };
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
    const { adminforth, statements } = adminforthWith(async () => ({ rows: [
      { withdrawal_id: "w-reorged", open_case_status: "open", block: "812", fee: "0.000021" },
      { withdrawal_id: "w-attention", open_case_status: "operator_attention", block: null, fee: null },
      { withdrawal_id: "w-plain", open_case_status: null, block: "9", fee: "1" },
    ] }));
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(rows.map((row) => row._display_status), ["reconciliation_required", "operator_attention", "confirmed"], phase);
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

test("the status filter offers only what a payout can reach", () => {
  // Migration 39: nothing moves a payout to cancelled.
  const status = withdrawals.columns.find((column) => column.name === "status");
  assert.deepEqual(status?.enum?.map((entry) => entry.value), ["queued", "signing", "broadcast", "confirming", "confirmed", "failed"]);
});

test("an unreadable reorg case fails the read instead of showing the raw status", async () => {
  const { adminforth } = adminforthWith(async () => { throw new Error("permission denied for table outbound_canonical_reorg_cases"); });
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
