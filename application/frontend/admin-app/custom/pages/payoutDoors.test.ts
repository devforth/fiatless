import { button, decide, drawn, mountPage, posted, refusalShown } from "../standin/mount.js";
import { badges } from "../standin/adminforth.js";

import assert from "node:assert/strict";
import test from "node:test";

const ID = "b5b50000-0000-4000-8000-000000000001";
const SHOW = "withdrawals:show";
const HOUR_AGO = new Date(Date.now() - 2 * 60 * 60 * 1000).toISOString();
const payout = (fields: Record<string, unknown>) => ({
  "/get_resource_data": { data: [{ id: ID, amount: "0.0085", _asset_symbol: "BTC", ...fields }] },
});
const shortfall = (body: unknown) => ({ [`GET /withdrawals/${ID}/shortfall`]: { body } });
const HELD = {
  held_by: [{ incident_id: "b5b50000-0000-4000-8000-0000000000aa", tx_hash: "ab".repeat(32) }],
  waiting_reason: "needs_operator",
};
const refusal = (code: string) => ({ status: 409, body: { error: { code, message: code } } });

test("Approve and Reject are drawn for a payout that waits for approval, and only with the approve key", async () => {
  const waiting = payout({ status: "needs_approval", approval_reason: "over the hourly limit" });
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:withdrawals.approve"],
    params: { id: ID },
    adminForth: waiting,
  });
  assert.ok(drawn(page, "Approve") && drawn(page, "Reject"));
  const without = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW],
    params: { id: ID },
    adminForth: waiting,
  });
  assert.equal(drawn(without, "Approve"), false);
  assert.equal(drawn(without, "Reject"), false);
});

test("Approve posts the reason to the payout's approve route, Reject to its reject route and shows a refusal in words", async () => {
  const keys = [SHOW, "custom:withdrawals.approve"];
  const waiting = payout({ status: "needs_approval" });
  const approve = await mountPage("pages/WithdrawalDetail.vue", {
    keys,
    params: { id: ID },
    adminForth: waiting,
    routes: { [`POST /withdrawals/${ID}/approve`]: { body: {} } },
  });
  await decide(approve, "Approve", "finance checked the customer");
  assert.deepEqual(posted(), [
    { route: `POST /withdrawals/${ID}/approve`, body: { reason: "finance checked the customer" } },
  ]);
  assert.equal(badges.refreshed, 1, "the sidebar's counts wait for the next signal");

  const reject = await mountPage("pages/WithdrawalDetail.vue", {
    keys,
    params: { id: ID },
    adminForth: waiting,
    routes: { [`POST /withdrawals/${ID}/reject`]: refusal("payout_not_awaiting_approval") },
  });
  await decide(reject, "Reject", "the customer asked to cancel");
  assert.deepEqual(posted(), [
    { route: `POST /withdrawals/${ID}/reject`, body: { reason: "the customer asked to cancel" } },
  ]);
  assert.equal(refusalShown(), "Nothing changed: this payout no longer waits for approval. Reload the page.");
});

// Approve asks for a fresh code, and the code's dialog says what is approved: the amount, the asset and the whole
// destination. Reject asks none: a rejection sends nothing.
test("Approve's code dialog names the amount, the asset and the destination; Reject asks for no code", async () => {
  const destination = "bc1qar0srrr7xfkvy5l643lydnw9re59gtzzwf5mdq";
  const listed: unknown[] = [];
  const modal = globalThis as { adminforthTwoFaModal?: unknown };
  modal.adminforthTwoFaModal = {
    async get2FaConfirmationResult(_title?: string, _verify?: unknown, content?: { items?: string[] }) {
      listed.push(content?.items);
      throw "Cancel";
    },
  };
  try {
    const keys = [SHOW, "custom:withdrawals.approve", "field:withdrawals.destination_address"];
    const waiting = payout({ status: "needs_approval", destination_address: destination });
    const asked = { status: 428, body: { error: "Enter the code", code: "step_up_required" } };
    const approve = await mountPage("pages/WithdrawalDetail.vue", {
      keys,
      params: { id: ID },
      adminForth: waiting,
      routes: { [`POST /withdrawals/${ID}/approve`]: asked },
    });
    await decide(approve, "Approve", "finance checked the customer");
    assert.deepEqual(listed, [[`Send 0.0085 BTC to ${destination}`]]);
    // The cancelled code leaves Approve's dialog open with its refusal.
    approve.unmount();

    const reject = await mountPage("pages/WithdrawalDetail.vue", {
      keys,
      params: { id: ID },
      adminForth: waiting,
      routes: { [`POST /withdrawals/${ID}/reject`]: { body: {} } },
    });
    await decide(reject, "Reject", "the customer asked to cancel");
    assert.equal(listed.length, 1, "Reject opened the code's dialog");
  } finally {
    delete modal.adminforthTwoFaModal;
  }
});

test("Send anyway is drawn only beside the transfer that holds the payout, and only with its key", async () => {
  const queued = payout({ status: "queued", created_at: new Date().toISOString() });
  const keys = [SHOW, "custom:payouts.release_repeated"];
  const details = async (setup: Parameters<typeof mountPage>[1]) => {
    const page = await mountPage("pages/WithdrawalDetail.vue", setup);
    await button(page, "Details")!.trigger("click");
    return page;
  };
  assert.ok(
    drawn(await details({ keys, params: { id: ID }, adminForth: queued, routes: shortfall(HELD) }), "Send anyway"),
  );
  const notHeld = await details({
    keys,
    params: { id: ID },
    adminForth: queued,
    routes: shortfall({ held_by: [], waiting_reason: "needs_operator" }),
  });
  assert.equal(drawn(notHeld, "Send anyway"), false, "drawn with no transfer holding the payout");
  assert.equal(
    drawn(
      await details({ keys: [SHOW], params: { id: ID }, adminForth: queued, routes: shortfall(HELD) }),
      "Send anyway",
    ),
    false,
  );
});

test("Send anyway posts the reason to the payout's release route and shows a refusal in words", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:payouts.release_repeated"],
    params: { id: ID },
    adminForth: payout({ status: "queued" }),
    routes: { ...shortfall(HELD), [`POST /withdrawals/${ID}/release`]: refusal("payout_not_held_by_an_outflow") },
  });
  await button(page, "Details")!.trigger("click");
  await decide(page, "Send anyway", "the transfer paid refund-2290", { confirm: "Send payout" });
  assert.deepEqual(posted(), [
    { route: `POST /withdrawals/${ID}/release`, body: { reason: "the transfer paid refund-2290" } },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing changed: no outside transfer holds this payout. Reload the page to see why it waits.",
  );
});

test("Fail payout is drawn for an overdue payout only with its key, and posts the reason to the fail route", async () => {
  const overdue = payout({ status: "queued", created_at: HOUR_AGO });
  const routes = { ...shortfall({}), [`POST /withdrawals/${ID}/fail`]: refusal("payout_still_in_its_lane") };
  const without = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW],
    params: { id: ID },
    adminForth: overdue,
    routes,
  });
  await button(without, "Details")!.trigger("click");
  assert.equal(drawn(without, "Fail payout"), false);

  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:withdrawals.fail"],
    params: { id: ID },
    adminForth: overdue,
    routes,
  });
  await button(page, "Details")!.trigger("click");
  await decide(page, "Fail payout", "the token was delisted");
  assert.deepEqual(posted(), [{ route: `POST /withdrawals/${ID}/fail`, body: { reason: "the token was delisted" } }]);
  assert.equal(
    refusalShown(),
    "Nothing changed: its lane may still pay it. This opens once the lane sets it aside or an hour after it was requested.",
  );
});
