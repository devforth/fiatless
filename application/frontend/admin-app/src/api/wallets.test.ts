import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, writeFileSync } from "node:fs";
import { initWalletsApi, listVariants } from "./wallets.js";

function harness() {
  const routes = new Map<string, (req: unknown, res: unknown) => Promise<void>>();
  const queries: { sql: string; params: unknown[] }[] = [];
  const client = {
    async query(sql: string, params: unknown[] = []) {
      queries.push({ sql, params });
      if (sql.includes("count(*)::int")) return { rows: [{ total: 2, chain_count: 1 }] };
      if (sql.includes("SELECT DISTINCT")) return { rows: [{ id: "chain", name: "Bitcoin", network: "SIGNET" }] };
      return { rows: [{ id: "one" }, { id: "two" }] };
    },
  };
  initWalletsApi(
    {
      get: (path: string, handler: (req: unknown, res: unknown) => Promise<void>) => routes.set(path, handler),
    } as never,
    {
      express: { authorize: (handler: unknown) => handler },
      resource: () => ({ dataConnector: { client } }),
    } as never,
  );
  let status = 200;
  let body: any;
  const res = {
    setHeader() {},
    status(code: number) {
      status = code;
      return res;
    },
    json(value: unknown) {
      body = value;
    },
  };
  return { routes, queries, res, result: () => ({ status, body }) };
}

test("the customer list escapes a search, takes only its own orders and never passes its last page", async () => {
  const h = harness();
  await h.routes.get("/admin/api/deposit-wallets/list")!(
    {
      adminUser: { permissions: ["deposit_wallets:list"] },
      query: { search: "hidden%", sort: "address; DROP TABLE wallets", page: "100" },
    },
    h.res,
  );
  assert.equal(h.queries[0].params[1], "%hidden\\%%");
  assert.equal(h.queries[0].params[2], false, "an address the viewer may not read is not searched");
  assert.equal(h.result().body.address_visible, false);
  assert.match(h.queries[2].sql, /ORDER BY d\.created_at DESC NULLS LAST, d\.id LIMIT \$5 OFFSET \$6$/);
  assert.equal(h.result().body.page, 1);
  assert.equal(h.queries[2].params.at(-1), 0);
});

test("customer catalogue filters by status, counts customers and restricts the address", async () => {
  const h = harness();
  await h.routes.get("/admin/api/deposit-wallets/list")!(
    { adminUser: { permissions: ["deposit_wallets:list"] }, query: { status: "syncing" } },
    h.res,
  );
  assert.equal(h.queries.length, 3);
  assert.equal(h.queries[0].params[3], "syncing");
  assert.match(h.queries[0].sql, /count\(DISTINCT d\.external_id\)::int AS customers/);
  assert.match(h.queries[0].sql, /CASE WHEN d\.history_sync_status = 'failed' THEN 'failed'[\s\S]*END = \$4/);
  assert.match(h.queries[2].sql, /CASE WHEN \$3::boolean THEN d.address END/);
  assert.match(h.queries[2].sql, /d.history_sync_failure_message/);
  // A wallet is created with its address: no allocation state or routing tag is read.
  assert.ok(h.queries.every(({ sql }) => !/\bd\.status\b|routing_tag|\bd\.failure_message\b/.test(sql)));
});

test("the customer list pages by ten as the S list asks, and never by a size it does not offer", async () => {
  for (const [asked, served] of [
    ["10", 10],
    ["50", 50],
    ["7", 25],
    ["1000", 25],
  ] as const) {
    const h = harness();
    await h.routes.get("/admin/api/deposit-wallets/list")!(
      { adminUser: { permissions: ["deposit_wallets:list"] }, query: { limit: asked } },
      h.res,
    );
    assert.equal(h.result().body.limit, served, asked);
    assert.equal(h.queries[2].params.at(-2), served, asked);
  }
});

test("an unknown customer status is ignored, not interpolated", async () => {
  const h = harness();
  await h.routes.get("/admin/api/deposit-wallets/list")!(
    { adminUser: { permissions: ["deposit_wallets:list"] }, query: { status: "ready' OR 1=1" } },
    h.res,
  );
  assert.equal(h.queries[0].params[3], null);
  assert.ok(h.queries.every(({ sql }) => !sql.includes("1=1")));
});

// The Go suite plans every statement in this file on a migrated schema as the console's role
// (internal/guards/console_sql_plans_test.go). Rewrite it with WRITE_WALLETS_SQL=1 npx tsx --test api/wallets.test.ts.
const PLANNED = new URL("./wallets.sql.json", import.meta.url);

test("the statements the Go suite plans are every statement the list can run", async () => {
  const variants = listVariants();
  if (process.env.WRITE_WALLETS_SQL === "1") writeFileSync(PLANNED, `${JSON.stringify(variants, null, 2)}\n`);
  assert.deepEqual(JSON.parse(readFileSync(PLANNED, "utf8")), variants, "api/wallets.sql.json is stale: rewrite it");
  assert.ok(Object.keys(variants).length >= 8, "fewer shapes than the list has");

  // Each statement a request runs is one of them, whatever it asks for.
  const planned = new Set(Object.values(variants));
  for (const [permissions, query] of [
    [["deposit_wallets:list"], { sort: "customer", direction: "asc" }],
    [["deposit_wallets:list", "field:deposit_wallets.address"], {}],
  ] as const) {
    const h = harness();
    await h.routes.get("/admin/api/deposit-wallets/list")!({ adminUser: { permissions }, query }, h.res);
    assert.ok(h.queries.length >= 3, "the list ran nothing");
    for (const { sql } of h.queries)
      assert.ok(planned.has(sql), `${JSON.stringify(query)} ran a statement nobody plans:\n${sql}`);
  }
});
