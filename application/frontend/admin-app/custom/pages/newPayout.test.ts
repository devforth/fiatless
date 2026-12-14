import { button, drawn, mountPage, posted, sent, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const TRX = {
  value: "b5b50000-0000-4000-8000-0000000000a1",
  label: "TRX",
  symbol: "TRX",
  coinCode: "trx",
  network: "nile",
  networkTitle: "Tron Nile",
  chain: "tron",
  networkId: "b5b50000-0000-4000-8000-0000000000e1",
  chainCode: "tron",
  standard: "native",
  decimals: 6,
  usesTag: false,
  destinationType: "address",
  takesFeePolicy: false,
};

test("a payout keeps the one submission id its review minted: Retry after an unknown result sends that same body", async () => {
  const page = await mountPage("pages/NewPayout.vue", {
    keys: ["custom:withdrawals.create"],
    routes: {
      "GET /withdrawals/options": { body: { assets: [TRX] } },
      "POST /withdrawals": { status: 504, body: { error: "The backend did not answer in time." } },
    },
  });
  await page.find("#payout-amount").setValue("1.5");
  await page.find("#payout-to").setValue("TQn9Y2khEsLJW1ChVWFMSMeRDow5KcbLSE");
  await page.find("#payout-reason").setValue("refund for order 1182");
  await button(page, "Review")!.trigger("click");
  await settle();
  await button(page, "Send payout")!.trigger("click");
  await settle();
  await button(page, "Retry")!.trigger("click");
  await settle();
  const [first, again] = posted();
  assert.equal(posted().length, 2);
  assert.deepEqual(again, first, "Retry sent another submission");
  assert.deepEqual(
    { ...(first.body as Record<string, unknown>), submission_id: "minted" },
    {
      submission_id: "minted",
      asset_id: TRX.value,
      amount: "1.5",
      destination: { address: "TQn9Y2khEsLJW1ChVWFMSMeRDow5KcbLSE", tag: null },
      fee_policy: null,
      reason: "refund for order 1182",
    },
  );
  assert.match(
    String((first.body as Record<string, unknown>).submission_id),
    /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
  );
});

test("a page left before its fee estimate is due asks for none", async () => {
  const page = await mountPage("pages/NewPayout.vue", {
    keys: ["custom:withdrawals.create"],
    routes: { "GET /withdrawals/options": { body: { assets: [TRX] } } },
  });
  await page.find("#payout-amount").setValue("1.5");
  await page.find("#payout-to").setValue("TQn9Y2khEsLJW1ChVWFMSMeRDow5KcbLSE");
  page.unmount();
  await new Promise((resolve) => setTimeout(resolve, 600));
  assert.deepEqual(
    sent.filter((request) => request.route.startsWith("GET /withdrawals/fee-estimate")),
    [],
    "the estimate went out after the page was left",
  );
});

const LINE = "This console cannot create payouts: its API key holds no payouts:write.";

test("a console whose key cannot create payouts shows that line and no form, and reads nothing more", async () => {
  const page = await mountPage("pages/NewPayout.vue", {
    keys: ["custom:withdrawals.create"],
    routes: { "GET /withdrawals/access": { body: { creates_payouts: false } } },
  });
  assert.ok(page.text().includes(LINE));
  assert.equal(page.find("#payout-amount").exists(), false, "the form shows for a key that cannot create payouts");
  const docs = page.findAll("a").find((link) => link.text() === "The console's key");
  assert.equal(docs?.attributes("href"), "https://devforth.github.io/fiatless/operate/run/access#console-key");
  assert.deepEqual(
    sent.map((request) => request.route),
    ["GET /withdrawals/access"],
  );
});

test("a create the backend refuses for the console's key shows that line, never the raw refusal", async () => {
  const page = await mountPage("pages/NewPayout.vue", {
    keys: ["custom:withdrawals.create"],
    routes: {
      "GET /withdrawals/access": { body: { creates_payouts: true } },
      "GET /withdrawals/options": { body: { assets: [TRX] } },
      "POST /withdrawals": {
        status: 403,
        body: { error: { code: "permission_denied", message: "permission denied" } },
      },
    },
  });
  assert.ok(!page.text().includes(LINE), "the line shows for a key that may create payouts");
  await page.find("#payout-amount").setValue("1.5");
  await page.find("#payout-to").setValue("TQn9Y2khEsLJW1ChVWFMSMeRDow5KcbLSE");
  await page.find("#payout-reason").setValue("refund for order 1182");
  await button(page, "Review")!.trigger("click");
  await settle();
  await button(page, "Send payout")!.trigger("click");
  await settle();
  assert.equal(posted().length, 1);
  assert.ok(page.text().includes(LINE), "a refused key shows no line");
  assert.ok(!page.text().includes("permission_denied"), "the raw refusal shows");
  assert.equal(drawn(page, "Send payout"), false, "the form stays after the key was refused");
});
