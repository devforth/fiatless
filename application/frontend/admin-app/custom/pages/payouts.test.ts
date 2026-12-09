import { mountPage, sent } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const LIST = { "/get_resource_data": { data: [], total: 0 } };
const LINE = "This console cannot create payouts: its API key holds no payouts:write.";
const newPayout = (page: Awaited<ReturnType<typeof mountPage>>) =>
  page.findAll("a").some((link) => link.text().includes("New payout"));

test("Payouts offers New payout only when the console's key may create payouts, and else says so", async () => {
  const may = await mountPage("pages/Payouts.vue", {
    keys: ["custom:withdrawals.create"],
    routes: { "GET /withdrawals/access": { body: { creates_payouts: true } } },
    adminForth: LIST,
  });
  assert.ok(newPayout(may), "no New payout for a key that may create payouts");
  assert.ok(!may.text().includes(LINE));
  may.unmount();

  const cannot = await mountPage("pages/Payouts.vue", {
    keys: ["custom:withdrawals.create"],
    routes: { "GET /withdrawals/access": { body: { creates_payouts: false } } },
    adminForth: LIST,
  });
  assert.ok(!newPayout(cannot), "New payout for a key that cannot create payouts");
  assert.ok(cannot.text().includes(LINE));
  const docs = cannot.findAll("a").find((link) => link.text() === "The console's key");
  assert.equal(docs?.attributes("href"), "https://devforth.github.io/fiatless/operate/run/access#console-key");
  cannot.unmount();

  // A read that fails leaves New payout: the create's own 403 still says why.
  const unknown = await mountPage("pages/Payouts.vue", {
    keys: ["custom:withdrawals.create"],
    routes: { "GET /withdrawals/access": { status: 502, body: { error: "The backend did not answer" } } },
    adminForth: LIST,
  });
  assert.ok(newPayout(unknown));
  assert.ok(!unknown.text().includes(LINE));
  unknown.unmount();

  // A role that may not create payouts sees neither, and the page asks nothing about the key.
  const reader = await mountPage("pages/Payouts.vue", { keys: [], adminForth: LIST });
  assert.ok(!newPayout(reader) && !reader.text().includes(LINE));
  assert.ok(!sent.some((request) => request.route === "GET /withdrawals/access"));
});
