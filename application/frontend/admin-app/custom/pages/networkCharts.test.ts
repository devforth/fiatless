import { button, mountPage, narrowPlot, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

import { listHref } from "../lib/chartMarks.js";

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

// The treasury's address opens its transactions, for a viewer who may list them; for any other it is plain text.
test("a network's treasury address opens the treasury's transactions, only for a viewer who may list them", async () => {
  const setup = {
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      [`GET /networks/${NET}/treasury`]: {
        body: {
          wallet_id: "w-1",
          address: "TTreasuryNiLe0000000000000000000001",
          explorer_url: null,
          chain_code: "tron",
        },
      },
    },
  };
  const treasuryOf = async (keys: string[]) => {
    const page = await mountPage("pages/NetworkDetail.vue", { ...setup, keys });
    for (const fold of ["Details", "Technical"]) await button(page, fold)!.trigger("click");
    return page.find("dd[title^=TTreasury]");
  };
  const keys = ["blockchains:list", "wallets:show"];
  assert.equal(
    (await treasuryOf([...keys, "wallet_transactions:list"])).find("a").attributes("href"),
    `/admin/resource/wallet_transactions?treasury=1&network=${NET}`,
  );
  const plain = await treasuryOf(keys);
  assert.match(plain.text(), /^TTreas/);
  assert.equal(plain.find("a").exists(), false);
});

// A month of in and out: 2 payments 5 days ago, 1 two days ago, 1 payout today.
async function mountMonth(): Promise<{ page: Awaited<ReturnType<typeof mountPage>>; days: string[] }> {
  const today = Date.UTC(new Date().getUTCFullYear(), new Date().getUTCMonth(), new Date().getUTCDate());
  const days = Array.from({ length: 30 }, (_, at) =>
    new Date(today - (29 - at) * 86_400_000).toISOString().slice(0, 10),
  );
  const row = (day: string, payments: number, payouts: number) => ({
    day,
    chain_asset_id: "a-1",
    symbol: "USDT",
    in_amount: String(payments * 5),
    payments,
    in_usd: String(payments * 5),
    payments_unpriced: 0,
    out_amount: String(payouts),
    payouts,
    out_usd: String(payouts),
    payouts_unpriced: 0,
  });
  const page = await mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list", "custom:balances.read", "payments:list"],
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      [`GET /networks/${NET}/flow?days=30`]: {
        body: { from: days[0], to: days[29], flow: [row(days[24], 2, 0), row(days[27], 1, 0), row(days[29], 0, 1)] },
      },
    },
  });
  return { page, days };
}

// On a narrow plot a mark of in and out takes a week: its bars count the week's payments and payouts, and its in opens
// them all.
test("a network's in and out marks sum a week where a day would be narrower than 44 px", async () => {
  const observer = globalThis.ResizeObserver;
  globalThis.ResizeObserver = narrowPlot(270);
  try {
    const { page, days } = await mountMonth();
    const flow = page.find('[aria-labelledby="network-flow"]');
    const cells = flow.findAll("[data-cell]");
    assert.equal(cells.length, 8, "four weeks of in and out");
    const [came, left] = cells.slice(6);
    assert.equal(
      came.attributes("href"),
      `/admin${listHref("payments", { from: days[23], to: days[29] }, { network: NET, status: "confirmed", scope: {} })}`,
    );
    assert.match(came.attributes("aria-label")!, /: in ≈ \$15\. Open 3 payments$/);
    assert.match(left.attributes("aria-label")!, /: out ≈ \$1, 1 payout$/);
    assert.match(flow.find(".s-marks").attributes("aria-label")!, /^In and out per week, past 30 days/);
    // Hovering the week lights its seven day bars.
    await came.trigger("mouseenter");
    const lit = flow.find("svg rect");
    assert.deepEqual(
      [Number(lit.attributes("x")).toFixed(2), Number(lit.attributes("width")).toFixed(2)],
      [((23 * 1000) / 30).toFixed(2), ((7 * 1000) / 30).toFixed(2)],
    );
  } finally {
    globalThis.ResizeObserver = observer;
  }
});

// The plot is measured after it is drawn, so a pointer resting there (as after Back from a mark's list) has already lit a
// day when the marks become weeks: the chart must redraw, not break on a mark that is gone.
test("a network's in and out chart redraws when its days become weeks under the pointer", async () => {
  const measures: (() => void)[] = [];
  const observer = globalThis.ResizeObserver;
  globalThis.ResizeObserver = class {
    constructor(report: (entries: { contentRect: { width: number } }[]) => void) {
      measures.push(() => report([{ contentRect: { width: 270 } }]));
    }
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
  try {
    const { page } = await mountMonth();
    const flow = () => page.find('[aria-labelledby="network-flow"]');
    const cells = () => flow().findAll("[data-cell]");
    assert.equal(cells().length, 60, "unmeasured: thirty days of in and out");
    await cells().at(-1)!.trigger("mouseenter");
    assert.ok(flow().find("svg rect").exists(), "the day is lit");
    for (const measure of measures) measure();
    await settle();
    assert.equal(cells().length, 8, "measured: four weeks of in and out");
    assert.equal(flow().find("svg rect").exists(), false, "the day's mark is gone, so nothing is lit");
    await button(page, "Count")!.trigger("click");
    assert.match(flow().find(".s-marks").attributes("aria-label")!, /^In and out per week/);
    assert.equal(button(page, "Count")!.attributes("aria-pressed"), "true", "its switch still works");
  } finally {
    globalThis.ResizeObserver = observer;
  }
});
