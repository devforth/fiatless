import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction } from "adminforth";
import heads, { HEAD_POLICY_SQL } from "./confirmation_policy_heads.js";

type Row = Record<string, unknown>;

function consoleReading(rows: Row[], fail = false) {
  const asked: unknown[][] = [];
  const adminforth = {
    resource: (name: string) => {
      assert.equal(name, "confirmation_policy_heads");
      return {
        dataConnector: {
          client: {
            query: async (sql: string, params: unknown[]) => {
              assert.equal(sql, HEAD_POLICY_SQL);
              asked.push(params);
              if (fail) throw new Error("permission denied for table confirmation_policies");
              return { rows };
            },
          },
        },
      };
    },
  };
  return { adminforth, asked };
}

const run = (phase: "list" | "show", rows: Row[], adminforth: unknown) => {
  const hook = heads.hooks?.[phase]?.afterDatasourceResponse as AfterDataSourceResponseFunction;
  return hook({ response: rows, adminforth } as unknown as Parameters<typeof hook>[0]);
};

test("a head shows who activated its version, when and why, from that very policy row", async () => {
  for (const phase of ["list", "show"] as const) {
    const { adminforth, asked } = consoleReading([
      {
        policy_id: "p",
        version: "1",
        created_by: "seed",
        change_reason: "initial",
        activated_at: "2026-11-01T00:00:00Z",
      },
      {
        policy_id: "p",
        version: "2",
        created_by: "operator:alice",
        change_reason: "raise to 30",
        activated_at: "2026-12-01T00:00:00Z",
      },
    ]);
    const rows: Row[] = [
      { blockchain_id: "moved", policy_id: "p", policy_version: 2 },
      { blockchain_id: "unread", policy_id: "q", policy_version: 1 },
    ];
    assert.deepEqual(await run(phase, rows, adminforth), { ok: true }, phase);
    assert.deepEqual(
      asked,
      [
        [
          ["p", "q"],
          ["2", "1"],
        ],
      ],
      phase,
    );
    assert.deepEqual(
      [rows[0].created_by, rows[0].change_reason, rows[0].activated_at],
      ["operator:alice", "raise to 30", "2026-12-01T00:00:00Z"],
      `${phase}: the head's version, not the first row of its id`,
    );
    assert.deepEqual([rows[1].created_by, rows[1].change_reason, rows[1].activated_at], [null, null, null], phase);
  }
});

test("a failed policy read still shows the head, with who, when and why missing", async () => {
  const { adminforth } = consoleReading([], true);
  const rows: Row[] = [{ blockchain_id: "n", policy_id: "p", policy_version: 1 }];
  assert.deepEqual(await run("show", rows, adminforth), { ok: true });
  assert.equal(rows[0].created_by, undefined);
});
