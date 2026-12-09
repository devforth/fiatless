import test from "node:test";
import assert from "node:assert/strict";
import {
  ACCEPTS_SQL,
  ARRIVALS_SQL,
  RECEIVED_SQL,
  dailySeries,
  initCustomerAssetsApi,
  rangeDays,
} from "./customerAssets.js";
import { CONSOLE_API_BASE } from "./fiatless.js";

type Handler = (req: unknown, res: unknown) => Promise<void>;
const ID = "00000000-0000-4000-8000-00000000000d";

test("a range is its UTC days ending today, oldest first", () => {
  assert.deepEqual(rangeDays(3, new Date("2026-12-02T23:30:00+05:00")), ["2026-11-30", "2026-12-01", "2026-12-02"]);
  assert.equal(rangeDays(90).length, 90);
});

test("every day of the range is drawn, an empty one as zero, and deposits count each transaction once", () => {
  const series = dailySeries(
    ["2026-11-30", "2026-12-01", "2026-12-02"],
    [
      { day: "2026-11-30", chain_asset_id: "u", symbol: "USDT", amount: "10.5", deposits: 1 },
      { day: "2026-11-30", chain_asset_id: "t", symbol: "TRX", amount: "3", deposits: 1 },
      { day: "2026-11-30", chain_asset_id: null, symbol: null, amount: "13.5", deposits: 1 },
      { day: "2026-12-02", chain_asset_id: "u", symbol: "USDT", amount: "1", deposits: 2 },
      { day: "2026-12-02", chain_asset_id: null, symbol: null, amount: "1", deposits: 2 },
      { day: "2026-10-01", chain_asset_id: null, symbol: null, amount: "9", deposits: 9 },
    ],
  );
  assert.deepEqual(series.deposits, [1, 0, 2]);
  assert.deepEqual(series.received, [
    { chain_asset_id: "t", symbol: "TRX", amounts: ["3", "0", "0"] },
    { chain_asset_id: "u", symbol: "USDT", amounts: ["10.5", "0", "1"] },
  ]);
});

test("the route answers what the viewer may see, and refuses a bad id or range before a read", async () => {
  const routes = new Map<string, Handler>();
  const queried: string[] = [];
  let found = true;
  initCustomerAssetsApi(
    { get: (path: string, handler: Handler) => routes.set(path, handler) } as never,
    {
      express: { authorize: (handler: Handler) => handler },
      resource: () => ({
        dataConnector: {
          client: {
            query: async (sql: string) => {
              queried.push(sql);
              if (sql === ACCEPTS_SQL) return { rows: found ? [{ all_assets: true, symbols: ["TRX", "USDT"] }] : [] };
              return { rows: [] };
            },
          },
        },
      }),
    } as never,
  );
  const route = routes.get(`${CONSOLE_API_BASE}/deposit-wallets/:id/assets`);
  assert.ok(route, "the route is registered");
  const call = async (id: string, days: unknown, permissions: string[]) => {
    const answer = { status: 200, body: {} as any };
    await route!(
      {
        params: { id },
        query: { days },
        adminUser: { permissions },
      },
      {
        setHeader: () => {},
        status(code: number) {
          answer.status = code;
          return this;
        },
        json(body: unknown) {
          answer.body = body;
          return this;
        },
      },
    );
    return answer;
  };
  const show = ["deposit_wallets:show"];
  assert.equal((await call("not-an-id", 30, show)).status, 400);
  assert.equal((await call(ID, 14, show)).status, 400);
  assert.equal(queried.length, 0, "a refused request read nothing");

  const shown = await call(ID, 30, show);
  assert.equal(shown.status, 200, JSON.stringify(shown.body));
  assert.equal(shown.body.all_assets, true);
  assert.deepEqual(shown.body.accepts, ["TRX", "USDT"]);
  assert.equal(shown.body.series, null, "no payments without payments:list");
  assert.ok(!queried.includes(ARRIVALS_SQL) && !queried.includes(RECEIVED_SQL));

  const full = await call(ID, 7, [...show, "payments:list", "chain_transactions:list"]);
  assert.equal(full.body.series.days.length, 7);
  assert.ok(queried.includes(ARRIVALS_SQL) && queried.includes(RECEIVED_SQL));

  found = false;
  assert.equal((await call(ID, 30, show)).status, 404);
  assert.equal((await call(ID, 30, [])).status, 403);
});
