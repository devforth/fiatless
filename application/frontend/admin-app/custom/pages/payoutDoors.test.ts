import { button, decide, drawn, mountPage, openDialog, posted, refusalShown, settle } from "../standin/mount.js";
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
    { route: `POST /withdrawals/${ID}/reject`, body: { reason: "the customer asked to cancel", not_paid_by: [] } },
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

const PAID = "This transaction paid it";
const UNPAID = "It was not paid";
const END = "custom:withdrawals.end";

test("the two ends of a stuck payout are drawn for its state, and only with their key", async () => {
  const drawnFor = async (keys: string[], fields: Record<string, unknown>) => {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, ...keys],
      params: { id: ID },
      adminForth: payout({ created_at: new Date().toISOString(), ...fields }),
      routes: shortfall({}),
    });
    if (button(page, "Details")!.attributes("aria-expanded") === "false")
      await button(page, "Details")!.trigger("click");
    return [drawn(page, PAID), drawn(page, UNPAID)];
  };
  for (const [fields, offered] of [
    [{ status: "needs_approval" }, [true, false]], // ends as not paid by Reject
    [{ status: "queued" }, [true, true]],
    [{ status: "signing" }, [true, true]],
    [{ status: "broadcast" }, [true, true]],
    [{ status: "confirming" }, [true, true]],
    [{ status: "confirmed" }, [false, false]],
    [{ status: "confirmed", _undone: true }, [false, true]],
    [{ status: "confirmed", _undone: true, _payment_reorged: true }, [false, false]], // it may land again
    [{ status: "failed" }, [false, false]],
  ] as const) {
    assert.deepEqual(await drawnFor([END], fields), offered, JSON.stringify(fields));
    assert.deepEqual(await drawnFor([], fields), [false, false], `without the key ${JSON.stringify(fields)}`);
  }
});

test("a stuck payout's page opens with its doors in sight; a new one's Details stay closed", async () => {
  const fresh = new Date().toISOString();
  for (const [fields, read, open] of [
    [{ status: "queued", created_at: fresh }, {}, "false"],
    [{ status: "confirmed", created_at: HOUR_AGO }, {}, "false"],
    [{ status: "queued", created_at: HOUR_AGO }, {}, "true"],
    [{ status: "queued", created_at: fresh }, { waiting_reason: "needs_operator" }, "true"],
    [{ status: "needs_approval", created_at: fresh }, HELD, "true"],
    [{ status: "confirmed", created_at: fresh, _undone: true }, {}, "true"],
  ] as const) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, END],
      params: { id: ID },
      adminForth: payout(fields),
      routes: shortfall(read),
    });
    assert.equal(button(page, "Details")!.attributes("aria-expanded"), open, JSON.stringify([fields, read]));
  }
});

test("This transaction paid it starts from the transfer that seems to have paid, and posts the hash and the reason", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "queued", created_at: HOUR_AGO }),
    routes: {
      ...shortfall(HELD),
      [`POST /withdrawals/${ID}/paid-by`]: {
        status: 409,
        body: { error: { code: "signed_send_may_land", message: "It may still land. Wait." } },
      },
    },
  });
  await decide(page, PAID, "sent by hand", { confirm: "It paid this payout" });
  assert.deepEqual(posted(), [
    { route: `POST /withdrawals/${ID}/paid-by`, body: { transaction: "ab".repeat(32), reason: "sent by hand" } },
  ]);
  assert.match(refusalShown(), /^It may still land\. Wait\./);

  page.unmount();
  const none = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "queued", created_at: HOUR_AGO }),
    routes: shortfall({}),
  });
  await decide(none, PAID, "sent by hand", { confirm: "It paid this payout" });
  assert.deepEqual(posted(), [], "sent without a hash");
});

test("It was not paid waits for the person's word on the chain and on each transfer that looks like the payout", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "queued", created_at: HOUR_AGO }),
    routes: { ...shortfall(HELD), [`POST /withdrawals/${ID}/fail`]: { body: { status: "failed" } } },
  });
  await decide(page, UNPAID, "the token was delisted", { confirm: "End as not paid" });
  assert.deepEqual(posted(), [], "sent before a tick");
  const [otherwise, checked] = openDialog().findAll('input[type="checkbox"]');
  await checked.setValue(true);
  assert.equal(button(openDialog(), "End as not paid")!.attributes("disabled"), "", "the transfer is not ticked");
  await otherwise.setValue(true);
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /withdrawals/${ID}/fail`,
      body: { checked_not_paid: true, not_paid_by: ["ab".repeat(32)], reason: "the token was delisted" },
    },
  ]);
});

test("Reject waits for the person's word on each transfer that looks like the payout, and sends it", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:withdrawals.approve"],
    params: { id: ID },
    adminForth: payout({ status: "needs_approval" }),
    routes: { ...shortfall(HELD), [`POST /withdrawals/${ID}/reject`]: { body: {} } },
  });
  await decide(page, "Reject", "a duplicate");
  assert.deepEqual(posted(), [], "sent before a tick");
  await openDialog().find('input[type="checkbox"]').setValue(true);
  await button(openDialog(), "Reject")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [
    { route: `POST /withdrawals/${ID}/reject`, body: { reason: "a duplicate", not_paid_by: ["ab".repeat(32)] } },
  ]);
});

test("beside a transfer that looks like the payout, Reject names the button that ends it, or whom to ask without its key", async () => {
  for (const [more, said, unsaid] of [
    [[END], /press “This transaction paid it” instead/, /custom:withdrawals\.end/],
    [[], /ask someone who may end a stuck payout \(custom:withdrawals\.end\)/, /This transaction paid it/],
  ] as const) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, "custom:withdrawals.approve", ...more],
      params: { id: ID },
      adminForth: payout({ status: "needs_approval" }),
      routes: shortfall(HELD),
    });
    await button(page, "Reject")!.trigger("click");
    await settle();
    assert.match(openDialog().text(), said);
    assert.doesNotMatch(openDialog().text(), unsaid);
    page.unmount();
  }
});

test("a set-aside payout links to its page, which ends it; a sweep has none and ends where it is listed", async () => {
  const item = {
    id: "b5b50000-0000-4000-8000-0000000000e1",
    lane: "payout",
    item_id: ID,
    chain_name: "Tron",
    network: "NILE",
    failure_code: "settlement_refused",
    consecutive_failures: 5,
    quarantined_at: HOUR_AGO,
  };
  const listed = (move_kind: string, keys: string[]) =>
    mountPage("components/SetAsideItems.vue", {
      keys: [SHOW, ...keys],
      props: { items: [{ ...item, move_kind }] },
      routes: { [`POST /withdrawals/${ID}/fail`]: { body: { status: "failed" } } },
    });
  const own = await listed("payout", [END]);
  assert.equal(drawn(own, UNPAID), false);
  assert.ok(own.html().includes(`/resource/withdrawals/show/${ID}`));
  assert.equal(drawn(await listed("sweep", []), UNPAID), false);
  const sweep = await listed("sweep", [END]);
  assert.equal(sweep.html().includes("/resource/withdrawals/show/"), false, "a sweep links to a page it has not");
  await button(sweep, UNPAID)!.trigger("click");
  await settle();
  await openDialog().find('input[type="checkbox"]').setValue(true);
  await openDialog().find('input[type="text"]').setValue("the address keeps its coins");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /withdrawals/${ID}/fail`,
      body: { checked_not_paid: true, not_paid_by: [], reason: "the address keeps its coins" },
    },
  ]);
});
