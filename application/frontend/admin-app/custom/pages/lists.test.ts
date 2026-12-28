import { button, mountPage, settle } from "../standin/mount.js";
import { adminForthApi, navigations, route } from "../standin/spa.js";

import assert from "node:assert/strict";
import test from "node:test";

const NILE = "ad16e7b1-48e9-4439-97df-6a0d0d71cfeb";
const LISTS = {
  "/get_resource_data": { data: [], total: 0 },
  "/get_resource_foreign_data": { items: [{ value: NILE, label: "Tron (NILE)" }] },
};
const lastFilters = () =>
  adminForthApi.calls.filter((call) => call.path === "/get_resource_data").at(-1)?.body.filters as unknown[];
const pillTexts = (page: Awaited<ReturnType<typeof mountPage>>) =>
  page.findAll(".ledger-pill").map((pill) => pill.text().trim());

test("a list opens on the filters its URL names, shows each as a pill and writes a change back to the URL", async () => {
  const page = await mountPage("pages/Payments.vue", {
    keys: ["payments:list"],
    query: { network: NILE, day: "2026-12-15", status: "confirmed" },
    adminForth: LISTS,
  });
  assert.deepEqual(lastFilters(), [
    { field: "state", operator: "eq", value: "confirmed" },
    { field: "blockchain_id", operator: "eq", value: NILE },
    { field: "event_time", operator: "gte", value: "2026-12-15T00:00:00.000Z" },
    { field: "event_time", operator: "lt", value: "2026-12-16T00:00:00.000Z" },
  ]);
  assert.deepEqual(pillTexts(page), ["Tron Nile", "15 Dec 2026", "Confirmed"]);
  // A set filter is its pill, not its control as well.
  assert.equal(page.find("#payments-status").exists(), false);

  await button(page, "Remove the status filter")!.trigger("click");
  await settle();
  assert.deepEqual(navigations.at(-1), { query: { network: NILE, day: "2026-12-15" } });
  assert.ok(lastFilters().every((filter) => (filter as { field?: string }).field !== "state"));

  // Back, or a link to the same list with another day, reads the URL again.
  Object.assign(route, { query: { network: NILE, day: "2026-12-14" } });
  await settle();
  assert.deepEqual(lastFilters().slice(1), [
    { field: "event_time", operator: "gte", value: "2026-12-14T00:00:00.000Z" },
    { field: "event_time", operator: "lt", value: "2026-12-15T00:00:00.000Z" },
  ]);
});

test("a customer's pill is named by their payments, never by the link", async () => {
  const query = { deposit_wallet: "d-1", customer: "globex-7" };
  const paid = { data: [{ id: "p-1", customer: "acme-42" }], total: 1 };
  const page = await mountPage("pages/Payments.vue", {
    keys: ["payments:list"],
    query,
    adminForth: { ...LISTS, "/get_resource_data": paid },
  });
  assert.deepEqual(pillTexts(page), ["acme-42"]);
  // Nothing read names them: the link's word is not shown.
  const empty = await mountPage("pages/Payments.vue", { keys: ["payments:list"], query, adminForth: LISTS });
  assert.deepEqual(pillTexts(empty), ["One customer"]);
});

test("a list the console refuses to read says why", async () => {
  const refusal = "A value in the request is not the id or the date it should be.";
  for (const [file, key, list] of [
    ["pages/Payments.vue", "payments:list", "Payments"],
    ["pages/Transactions.vue", "wallet_transactions:list", "Transactions"],
  ]) {
    const page = await mountPage(file, {
      keys: [key],
      query: { network: "nope" },
      adminForth: { ...LISTS, "/get_resource_data": { error: refusal } },
    });
    assert.equal(page.find(".ledger-failed").text(), `Error: ${list} could not be read. ${refusal}Try again`);
  }
});

test("Payouts read a network chart's day, network, status and exact asset from the URL, by creation time", async () => {
  await mountPage("pages/Payouts.vue", {
    keys: [],
    query: { network: NILE, day: "2026-12-15", status: "confirmed", asset_id: "a-1" },
    adminForth: { "/get_resource_data": { data: [], total: 0 } },
  });
  assert.deepEqual(lastFilters(), [
    { field: "status", operator: "eq", value: "confirmed" },
    { field: "blockchain_id", operator: "eq", value: NILE },
    { field: "created_at", operator: "gte", value: "2026-12-15T00:00:00.000Z" },
    { field: "created_at", operator: "lt", value: "2026-12-16T00:00:00.000Z" },
    { field: "chain_asset_id", operator: "eq", value: "a-1" },
  ]);
});

test("Transactions say that a stranger's address got a held payment, and nothing of any other", async () => {
  const debit = {
    state: "confirmed",
    wallet_amount: "-1",
    symbol: "TRX",
    recipient_address: "TShopAddress0000000000000000000001",
  };
  const page = await mountPage("pages/Transactions.vue", {
    keys: ["wallet_transactions:list", "field:wallet_transactions.recipient_address"],
    adminForth: {
      ...LISTS,
      "/get_resource_data": {
        data: [
          { ...debit, id: "m-1", _held_payment: true },
          { ...debit, id: "m-2" },
        ],
        total: 2,
      },
    },
  });
  assert.deepEqual(
    page.findAll(".ledger-chip").map((chip) => chip.text()),
    ["Held payment"],
  );
});

test("Transactions' treasury scope reads the treasury wallets first, then lists their movements", async () => {
  await mountPage("pages/Transactions.vue", {
    keys: ["wallet_transactions:list"],
    query: { treasury: "1", day: "2026-12-15" },
    routes: { "GET /treasury-wallets": { body: { wallets: [{ network_id: NILE, wallet_id: "w-t1" }] } } },
    adminForth: LISTS,
  });
  assert.deepEqual(lastFilters().at(-1), { field: "wallet_id", operator: "in", value: ["w-t1"] });
});
