import {
  button,
  decide,
  drawn,
  mountPage,
  narrowPlot,
  openDialog,
  posted,
  refusalShown,
  settle,
} from "../standin/mount.js";
import { adminForthApi } from "../standin/spa.js";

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
            assets: [],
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
          scope: { deposit_wallet_id: CUSTOMER, chain_asset_id: "a-1" },
        },
      )}`,
    );
    assert.match(cells[3].attributes("aria-label")!, /: 21 USDT\. Open 3 payments$/);
    assert.match(chart.find(".s-marks").attributes("aria-label")!, /^USDT received per week, past 30 days/);
  } finally {
    globalThis.ResizeObserver = observer;
  }
});

const failedCustomer = (keys: string[], code: string) =>
  mountPage("pages/Customer.vue", {
    keys: ["deposit_wallets:show", ...keys],
    params: { id: CUSTOMER },
    adminForth: {
      "/get_resource_data": {
        data: [
          {
            id: CUSTOMER,
            external_id: "user-49230",
            blockchain_id: NET,
            _chain_name: "tron",
            history_sync_status: "failed",
            history_sync_failure_code: code,
            history_sync_failure_message: "Wallet history stopped: 403",
          },
        ],
      },
    },
    routes: {
      [`POST /wallets/${CUSTOMER}/resume-history`]: {
        status: 409,
        body: { error: { code: "address_used_before", message: "raw" } },
      },
    },
  });

test("a customer whose history failed shows why, with Retry for its key's holder unless the address was used before", async () => {
  const without = await failedCustomer([], "history_backfill_attempts_exhausted");
  assert.ok(without.text().includes("History failed"));
  assert.ok(without.text().includes("Wallet history stopped: 403"));
  assert.equal(drawn(without, "Retry"), false);

  for (const code of [
    "history_address_used_before",
    "history_evm_node_state_nonce_nonzero",
    "history_evm_node_state_code_present",
  ]) {
    const used = await failedCustomer(["*"], code);
    assert.match(used.text(), /Used before Fiatless/, code);
    assert.equal(drawn(used, "Retry"), false, code);
  }
  assert.equal(drawn(await failedCustomer(["*"], "history_evm_node_state_balance_mismatch"), "Retry"), true);

  const failed = await failedCustomer(["custom:lane_items.return"], "history_backfill_attempts_exhausted");
  await decide(failed, "Retry", "the key was wrong");
  assert.ok(openDialog().text().includes("history_backfill_attempts_exhausted"));
  assert.deepEqual(posted(), [
    { route: `POST /wallets/${CUSTOMER}/resume-history`, body: { reason: "the key was wrong" } },
  ]);
  assert.match(refusalShown(), /^Nothing changed: this address was used before Fiatless/);
});

// The line, and the dialog with it, may be gone from what the page reads.
test("a customer's page reads again once the Retry dialog closes, never under it", async () => {
  const page = await failedCustomer(["custom:lane_items.return"], "history_backfill_attempts_exhausted");
  await button(page, "Retry")!.trigger("click");
  const read = adminForthApi.calls.length;
  window.dispatchEvent(new Event("online"));
  await new Promise((done) => setTimeout(done, 300));
  assert.equal(adminForthApi.calls.length, read);
  await button(openDialog(), "Cancel")!.trigger("click");
  await settle();
  assert.equal(adminForthApi.calls.length, read + 1);
});
