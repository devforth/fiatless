import { button, mountPage, posted, settle } from "../standin/mount.js";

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
