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
      if (sql.includes("wallet_id = ANY"))
        return { rows: [{ wallet_id: "one", confirmed_amount: "9007199254740993.123456789012345678" }] };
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

test("wallet catalogue refuses callers without its list permission before any query", async () => {
  const h = harness();
  await h.routes.get("/admin/api/wallets/list")!({ adminUser: { permissions: ["wallets:show"] }, query: {} }, h.res);
  assert.equal(h.result().status, 403);
  assert.equal(h.queries.length, 0);
});

test("wallet catalogue batches balances, preserves exact amounts, and gates address queries", async () => {
  const h = harness();
  await h.routes.get("/admin/api/wallets/list")!(
    {
      adminUser: { permissions: ["wallets:list", "wallets:show"] },
      query: { search: "hidden%", sort: "address; DROP TABLE wallets", page: "100", limit: "999999" },
    },
    h.res,
  );
  assert.equal(h.result().status, 200);
  assert.equal(h.queries.length, 4, "one batch for the whole page, not one balance query per wallet");
  assert.equal(h.result().body.rows[0].balances[0].confirmed_amount, "9007199254740993.123456789012345678");
  assert.deepEqual(h.result().body.rows[1].balances, []);
  assert.equal(h.result().body.address_visible, false);
  assert.equal(h.result().body.page, 1);
  assert.equal(h.result().body.limit, 25);
  assert.equal(h.queries[0].params[2], false);
  assert.equal(h.queries[0].params[1], "%hidden\\%%");
  assert.match(h.queries[2].sql, /CASE WHEN \$3::boolean THEN w.address END/);
  assert.match(h.queries[2].sql, /ORDER BY b.name ASC/);
  assert.doesNotMatch(h.queries[2].sql, /DROP TABLE/);
  // The page's ids are cut first, then ordered again: their join keeps no order.
  assert.match(
    h.queries[2].sql,
    /ORDER BY b\.name ASC NULLS LAST, w\.id LIMIT \$4 OFFSET \$5\) page\s+JOIN public\.wallets w ON w\.id = page\.id [^]*ORDER BY b\.name ASC NULLS LAST, w\.id$/,
  );
});

test("list permission alone cannot read or search balances or last activity", async () => {
  const h = harness();
  await h.routes.get("/admin/api/wallets/list")!(
    { adminUser: { permissions: ["wallets:list"] }, query: { search: "BTC" } },
    h.res,
  );
  assert.equal(h.result().body.balances_visible, false);
  assert.equal(h.result().body.rows[0].balances, undefined);
  assert.equal(h.queries.length, 3);
  assert.ok(h.queries.every(({ sql }) => !/wallet_asset_balances|wallet_assets|wallet_activity/.test(sql)));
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

test("the statements the Go suite plans are every statement the two lists can run", async () => {
  const variants = listVariants();
  if (process.env.WRITE_WALLETS_SQL === "1") writeFileSync(PLANNED, `${JSON.stringify(variants, null, 2)}\n`);
  assert.deepEqual(JSON.parse(readFileSync(PLANNED, "utf8")), variants, "api/wallets.sql.json is stale: rewrite it");
  assert.ok(Object.keys(variants).length >= 30, "fewer shapes than the lists have");

  // Each statement a request runs is one of them, whatever it asks for.
  const planned = new Set(Object.values(variants));
  for (const [route, permissions, query] of [
    [
      "/admin/api/wallets/list",
      ["wallets:list", "wallets:show", "field:wallets.address"],
      { sort: "activity", direction: "desc" },
    ],
    ["/admin/api/wallets/list", ["wallets:list"], { sort: "address" }],
    ["/admin/api/deposit-wallets/list", ["deposit_wallets:list"], { sort: "customer", direction: "asc" }],
    ["/admin/api/deposit-wallets/list", ["deposit_wallets:list", "field:deposit_wallets.address"], {}],
  ] as const) {
    const h = harness();
    await h.routes.get(route)!({ adminUser: { permissions }, query }, h.res);
    assert.ok(h.queries.length >= 3, `${route} ran nothing`);
    for (const { sql } of h.queries)
      assert.ok(planned.has(sql), `${route} ${JSON.stringify(query)} ran a statement nobody plans:\n${sql}`);
  }
});
