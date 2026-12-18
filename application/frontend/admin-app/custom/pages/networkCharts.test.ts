import { button, mountPage } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const NET = "b5b50000-0000-4000-8000-0000000000e1";

// Rates are off under the shipped settings: the network's treasury in dollars has no close, so no line at $0.
test("a network's treasury chart with no close yet says so and draws no line", async () => {
  const page = await mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list", "custom:balances.read"],
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      "GET /holdings?days=30": {
        body: {
          days: ["2026-11-20", "2026-11-21"],
          holdings: [
            { network_id: NET, asset_id: "a-1", coin: "c-1", provable: true, amounts: ["10", "10"] },
            { network_id: NET, asset_id: "a-2", coin: "c-2", provable: true, amounts: ["5", "5"] },
          ],
          closes: [],
          counts: [],
        },
      },
    },
  });
  const chart = page.find('[aria-labelledby="network-chart"]');
  assert.match(chart.text(), /No daily price yet/);
  assert.equal(chart.find("svg").exists(), false);
});

// Payments that kept no price have no dollars: the amounts say so, and the counts still show them.
test("a network's money in and out with no price says so in dollars and shows its counts", async () => {
  const day = new Date().toISOString().slice(0, 10);
  const page = await mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list", "custom:balances.read"],
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      [`GET /networks/${NET}/flow?days=30`]: {
        body: {
          from: day,
          to: day,
          flow: [
            {
              day,
              chain_asset_id: "a-1",
              symbol: "USDT",
              in_amount: "5",
              payments: 2,
              in_usd: "0",
              payments_unpriced: 2,
              out_amount: "0",
              payouts: 0,
              out_usd: "0",
              payouts_unpriced: 0,
            },
          ],
        },
      },
    },
  });
  const flow = () => page.find('[aria-labelledby="network-flow"]');
  assert.match(flow().text(), /No prices for these days/);
  await button(page, "Count")!.trigger("click");
  assert.doesNotMatch(flow().text(), /No prices for these days/);
  assert.ok(flow().find("svg").exists(), "counted, the day's bar is drawn");
});

// A role may list payments and not payouts or the treasury's movements: only the in side opens a list; the out side
// and the treasury's days say how many.
test("a network's charts open each list only to a viewer who may list it", async () => {
  const day = new Date().toISOString().slice(0, 10);
  const page = await mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list", "custom:balances.read", "payments:list"],
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      "GET /holdings?days=30": {
        body: {
          days: [day],
          holdings: [{ network_id: NET, asset_id: "a-1", coin: "c-1", provable: true, amounts: ["10"] }],
          closes: [{ coin: "c-1", day, price: "2" }],
          counts: [{ network_id: NET, asset_id: "a-1", day, transactions: 4 }],
        },
      },
      [`GET /networks/${NET}/flow?days=30`]: {
        body: {
          from: day,
          to: day,
          flow: [
            {
              day,
              chain_asset_id: "a-1",
              symbol: "USDT",
              in_amount: "5",
              payments: 2,
              in_usd: "5",
              payments_unpriced: 0,
              out_amount: "1",
              payouts: 1,
              out_usd: "1",
              payouts_unpriced: 0,
            },
          ],
        },
      },
    },
  });
  const [came, left] = page.find('[aria-labelledby="network-flow"]').findAll("[data-cell]");
  assert.match(came.attributes("href") ?? "", /^\/admin\/resource\/payments\?/);
  assert.equal(left.element.tagName, "SPAN", "no payouts list to open");
  assert.match(left.attributes("aria-label")!, /, 1 payout$/);
  const [held] = page.find('[aria-labelledby="network-chart"]').findAll("[data-cell]");
  assert.equal(held.element.tagName, "SPAN", "no treasury movements to open");
  assert.match(held.attributes("aria-label")!, /, 4 transactions$/);
});
