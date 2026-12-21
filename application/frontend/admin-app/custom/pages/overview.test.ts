import { button, mountPage, narrowPlot, sent, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

import { listHref } from "../lib/chartMarks.js";

const today = Date.UTC(new Date().getUTCFullYear(), new Date().getUTCMonth(), new Date().getUTCDate());
const days = Array.from({ length: 30 }, (_, at) => new Date(today - (29 - at) * 86_400_000).toISOString().slice(0, 10));
// A month of one treasury asset held at 10, closing at 2 and later 3, with 3 movements today.
const month = {
  "GET /holdings?days=30": {
    body: {
      days,
      holdings: [{ network_id: "n-1", asset_id: "a-1", coin: "c-1", provable: true, amounts: days.map(() => "10") }],
      closes: [
        { coin: "c-1", day: days[0], price: "2" },
        { coin: "c-1", day: days[28], price: "3" },
      ],
      counts: [{ network_id: "n-1", asset_id: "a-1", day: days[29], transactions: 3 }],
    },
  },
};

test("Home's treasury chart: its own total at each day's close, a mark a day opening that day's movements, a 7/30 switch", async () => {
  const page = await mountPage("pages/Overview.vue", {
    keys: ["custom:balances.read", "wallet_transactions:list"],
    routes: month,
  });
  const chart = page.find('[aria-labelledby="home-chart"]');
  // The newest day at its carried close: 10 at 3.
  assert.match(chart.find(".s-chart-total").text(), /≈ \$30/);
  const cells = chart.findAll("[data-cell]");
  assert.equal(cells.length, 30);
  assert.equal(cells[29].attributes("href"), `/admin/resource/wallet_transactions?treasury=1&day=${days[29]}`);
  assert.equal(
    cells[29].attributes("aria-label"),
    `${cells[29].attributes("aria-label")!.split(":")[0]}: ≈ $30. Open 3 transactions`,
  );
  assert.equal(cells[0].element.tagName, "SPAN", "a day with no movement is no link");
  await cells[29].trigger("focus");
  assert.match(chart.find(".s-tip").text(), /Price from/);

  await button(page, "7 days")!.trigger("click");
  await settle();
  assert.ok(sent.some((request) => request.route === "GET /holdings?days=7"));
});

// A phone's plot gives 30 days under 9 px each: a mark takes a week ending today, the two oldest days joined to the
// first week, each at least 44 px.
test("Home's treasury marks take a week where a day would be narrower than 44 px", async () => {
  const observer = globalThis.ResizeObserver;
  globalThis.ResizeObserver = narrowPlot(263);
  try {
    const page = await mountPage("pages/Overview.vue", {
      keys: ["custom:balances.read", "wallet_transactions:list"],
      routes: month,
    });
    const chart = page.find('[aria-labelledby="home-chart"]');
    const cells = chart.findAll("[data-cell]");
    assert.equal(cells.length, 4);
    assert.deepEqual(
      chart.findAll(".s-marks-col").map((column) => (column.element as HTMLElement).style.flexGrow),
      ["9", "7", "7", "7"],
    );
    assert.equal(
      cells[3].attributes("href"),
      `/admin${listHref("transactions", { from: days[23], to: days[29] }, { scope: { treasury: "1" } })}`,
    );
    assert.match(cells[3].attributes("aria-label")!, /: ≈ \$30\. Open 3 transactions$/);
    assert.match(chart.find(".s-marks").attributes("aria-label")!, /^Treasury per week, past 30 days/);
    // Hovering a week puts the hairline on its last day, whose holding the mark states.
    await cells[2].trigger("mouseenter");
    assert.equal(chart.find(".s-chart-rule").attributes("style"), `left: ${((22.5 / 30) * 100).toFixed(2)}%;`);
  } finally {
    globalThis.ResizeObserver = observer;
  }
});

// The seeded merchant reads balances but not the treasury's movements: a day says how many, and opens nothing.
test("Home's treasury days open nothing to a viewer who may not list the treasury's movements", async () => {
  const page = await mountPage("pages/Overview.vue", { keys: ["custom:balances.read"], routes: month });
  const cells = page.find('[aria-labelledby="home-chart"]').findAll("[data-cell]");
  assert.equal(cells.length, 30);
  assert.equal(cells.filter((cell) => cell.element.tagName !== "SPAN").length, 0, "no day is a link");
  assert.match(cells[29].attributes("aria-label")!, /: ≈ \$30, 3 transactions$/);
});

// Rates are off under the shipped settings: no close, so no dollars, and never a treasury drawn at $0.
test("Home's treasury chart with no close yet says so and draws no line", async () => {
  const days = ["2026-11-20", "2026-11-21"];
  const page = await mountPage("pages/Overview.vue", {
    keys: ["custom:balances.read"],
    routes: {
      "GET /holdings?days=30": {
        body: {
          days,
          holdings: [{ network_id: "n-1", asset_id: "a-1", coin: "c-1", provable: true, amounts: ["10", "10"] }],
          closes: [],
          counts: [],
        },
      },
    },
  });
  const chart = page.find('[aria-labelledby="home-chart"]');
  assert.match(chart.text(), /No daily price yet/);
  assert.equal(chart.find("svg").exists(), false);
  assert.equal(chart.find(".s-chart-total").exists(), false);
});

test("Home's approval line follows what needs a person, and only once Home has read it", async () => {
  const answer = globalThis.fetch;
  let release = () => {};
  const held = new Promise<void>((resolve) => (release = resolve));
  globalThis.fetch = async (input, init) => {
    if (String(input).includes("/overview/attention")) await held;
    return answer(input, init);
  };
  try {
    const page = await mountPage("pages/Overview.vue", {
      keys: ["withdrawals:list", "custom:payout_limits.configure"],
      routes: {
        "GET /payout-approval": { body: { mode: "auto", rates_enabled: false } },
        "GET /overview/attention": { status: 500, body: { error: "down" } },
      },
    });
    const html = () => page.html();
    assert.doesNotMatch(html(), /Every payout waits for approval/, "the line showed before Home read what waits");

    release();
    await settle();
    assert.match(html(), /Could not read payouts\./);
    const line = html().indexOf("Every payout waits for approval: prices are off.");
    assert.ok(line > 0, "no approval line once Home has read");
    assert.ok(line > html().indexOf('id="home-attention"'), "the approval line comes before what needs a person");
  } finally {
    globalThis.fetch = answer;
  }
});
