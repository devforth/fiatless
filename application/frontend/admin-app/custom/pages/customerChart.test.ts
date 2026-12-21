import { mountPage, narrowPlot } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

import { listHref } from "../lib/chartMarks.js";

const CUSTOMER = "b5b50000-0000-4000-8000-0000000000c1";
const NET = "b5b50000-0000-4000-8000-0000000000e1";

// On a narrow plot the customer's day bars stay, and a mark takes a week of them: it counts the week's payments and opens
// them all.
test("a customer's received marks sum a week where a day would be narrower than 44 px", async () => {
  const today = Date.UTC(new Date().getUTCFullYear(), new Date().getUTCMonth(), new Date().getUTCDate());
  const days = Array.from({ length: 30 }, (_, at) =>
    new Date(today - (29 - at) * 86_400_000).toISOString().slice(0, 10),
  );
  const payments = days.map((_, at) => (at === 25 ? 2 : at === 29 ? 1 : 0));
  const observer = globalThis.ResizeObserver;
  globalThis.ResizeObserver = narrowPlot(300);
  try {
    const page = await mountPage("pages/Customer.vue", {
      keys: ["deposit_wallets:show"],
      params: { id: CUSTOMER },
      adminForth: {
        "/get_resource_data": {
          data: [{ id: CUSTOMER, external_id: "user-50914", blockchain_id: NET, _chain_name: "tron" }],
        },
      },
      routes: {
        [`GET /deposit-wallets/${CUSTOMER}/assets?days=30`]: {
          body: {
            all_assets: true,
            accepts: [],
            assets: [],
            arrivals: [],
            series: {
              days,
              received: [
                { chain_asset_id: "a-1", symbol: "USDT", amounts: payments.map((n) => String(n * 7)), payments },
              ],
            },
          },
        },
      },
    });
    const chart = page.find('[aria-labelledby="customer-received"]');
    const cells = chart.findAll("[data-cell]");
    assert.equal(cells.length, 4, "four weeks of thirty day bars");
    assert.deepEqual(
      chart.findAll(".s-marks-col").map((column) => (column.element as HTMLElement).style.flexGrow),
      ["9", "7", "7", "7"],
    );
    assert.equal(
      cells[3].attributes("href"),
      `/admin${listHref(
        "payments",
        { from: days[23], to: days[29] },
        {
          network: NET,
          status: "confirmed",
          scope: { deposit_wallet_id: CUSTOMER, customer: "user-50914", chain_asset_id: "a-1" },
        },
      )}`,
    );
    assert.match(cells[3].attributes("aria-label")!, /: 21 USDT\. Open 3 payments$/);
    assert.match(chart.find(".s-marks").attributes("aria-label")!, /^USDT received per week, past 30 days/);
  } finally {
    globalThis.ResizeObserver = observer;
  }
});
