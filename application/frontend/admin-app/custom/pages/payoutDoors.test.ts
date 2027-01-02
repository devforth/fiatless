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
const TRANSFER = {
  incident_id: "b5b50000-0000-4000-8000-0000000000aa",
  chain_transaction_id: "b5b50000-0000-4000-8000-0000000000ab",
  tx_hash: "ab".repeat(32),
};
const HELD = { held_by: [TRANSFER], waiting_reason: "needs_operator" };
// An equal failed payout's transaction that no block holds.
const EARLIER = { incident_id: null, chain_transaction_id: null, tx_hash: "cd".repeat(32) };
const MAY_ARRIVE = { held_by: [EARLIER], waiting_reason: "needs_operator" };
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
  // After a restore the lost database may have sent it.
  assert.doesNotMatch(openDialog().text(), /nothing was sent/i);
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
  // A stuck payout's Details open by themselves.
  const details = (setup: Parameters<typeof mountPage>[1]) => mountPage("pages/WithdrawalDetail.vue", setup);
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

const TWICE = /If both arrived, the customer would be paid twice\./;
const GOES_OUT = /this one goes out by itself, or fails if its attempts are spent, or this page offers “Send anyway”/;

test("beside an earlier payout that may still arrive there is no Send anyway and no case, but its transaction and why this one waits", async () => {
  const keys = [SHOW, "custom:payouts.release_repeated", "custom:balances.read", "outbound_reconciliation_cases:list"];
  const shown = (read: unknown) =>
    mountPage("pages/WithdrawalDetail.vue", {
      keys,
      params: { id: ID },
      adminForth: payout({ status: "queued", _chain_code: "tron" }),
      routes: shortfall(read),
    });
  const page = await shown(MAY_ARRIVE);
  assert.match(page.text(), /An earlier payout may still arrive:\s*cdcdcd/);
  assert.match(page.text(), TWICE);
  assert.match(page.text(), GOES_OUT);
  assert.doesNotMatch(page.text(), /Looks paid by|Its case|sent outside Fiatless/);
  // Its network's scanner is stopped: that comes first, and the page says so.
  assert.match((await shown({ ...MAY_ARRIVE, waiting_reason: "network_unavailable" })).text(), /its scanner is behind/);
  assert.equal(drawn(page, "Send anyway"), false, "drawn though both payouts would pay");

  // Beside a transfer that paid, too: the backend releases a payout from every row or from none.
  const both = await shown({ ...HELD, held_by: [TRANSFER, EARLIER] });
  assert.match(both.text(), /Looks paid by\s*ababab/);
  assert.match(both.text(), /Its case/);
  assert.match(both.text(), TWICE);
  assert.doesNotMatch(both.text(), GOES_OUT, "the transfer still holds it then");
  assert.equal(drawn(both, "Send anyway"), false, "drawn beside a transfer though the earlier payout may arrive");

  // The chain holds a transfer before its case is written: no link to a case that is not there.
  const fresh = await shown({ ...HELD, held_by: [{ ...TRANSFER, incident_id: null }] });
  assert.match(fresh.text(), /Looks paid by/);
  assert.doesNotMatch(fresh.text(), /Its case/);
  assert.equal(drawn(fresh, "Send anyway"), true);
});

test("a payout that waits for an earlier one says how to end the wait on its network, to whoever may end a payout", async () => {
  const gap = (fields: Record<string, unknown>) => ({ ...MAY_ARRIVE, nonce_gap: { ...NONCES, ...fields } });
  const FIRST =
    /If the earlier one failed, press “Fill empty nonce” to stop it: it shows here once a later payout is sent\. If there is none, first make a small.*If it is confirmed, follow the runbook/;
  const PRESS =
    /If the earlier one failed, press “Fill empty nonce” to stop it\. If it is confirmed, follow the runbook/;
  const COIN =
    /On Bitcoin that may never happen\. If the earlier one failed, wait, or pay by hand, but only with its coin.*If it is confirmed, do not:/;
  for (const [fields, read, says] of [
    [{ status: "queued", _chain_code: "ethereum" }, MAY_ARRIVE, [GOES_OUT, FIRST]],
    [{ status: "queued", _chain_code: "evm-8453" }, gap({}), [GOES_OUT, PRESS]],
    [{ status: "queued", _chain_code: "bsc" }, gap({ empty_nonce: null, fill_status: "requested" }), [GOES_OUT]],
    [{ status: "broadcast", _chain_code: "ethereum" }, gap({}), [PRESS]],
    [{ status: "queued", _chain_code: "bitcoin" }, MAY_ARRIVE, [GOES_OUT, COIN]],
    [{ status: "queued", _chain_code: "xrpl" }, MAY_ARRIVE, [GOES_OUT]],
    [{ status: "needs_approval", _chain_code: "bitcoin" }, MAY_ARRIVE, []],
  ] as const) {
    for (const keys of [[SHOW, END], [SHOW]]) {
      const page = await mountPage("pages/WithdrawalDetail.vue", {
        keys,
        params: { id: ID },
        adminForth: payout(fields),
        routes: shortfall(keys.includes(END) ? read : { ...read, nonce_gap: null }),
      });
      const text = page.text();
      const row = JSON.stringify([keys, fields]);
      assert.match(text, TWICE, row);
      for (const words of [GOES_OUT, FIRST, PRESS, COIN])
        assert.equal(
          words.test(text),
          (says as readonly RegExp[]).includes(words) && (words === GOES_OUT || keys.includes(END)),
          `${row} ${words}`,
        );
      page.unmount();
    }
  }
});

test("Send anyway names the button that ends the payout only to a viewer who has it", async () => {
  for (const [more, said, unsaid] of [
    [[END], /press “This transaction paid it” instead/, /custom:withdrawals\.end/],
    [[], /ask someone who may end a stuck payout \(custom:withdrawals\.end\)/, /This transaction paid it/],
  ] as const) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, "custom:payouts.release_repeated", ...more],
      params: { id: ID },
      adminForth: payout({ status: "queued" }),
      routes: shortfall(HELD),
    });
    await button(page, "Send anyway")!.trigger("click");
    await settle();
    assert.match(openDialog().text(), said);
    assert.doesNotMatch(openDialog().text(), unsaid);
    page.unmount();
  }
});

test("Send anyway posts the reason to the payout's release route and shows a refusal in words", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:payouts.release_repeated"],
    params: { id: ID },
    adminForth: payout({ status: "queued" }),
    routes: { ...shortfall(HELD), [`POST /withdrawals/${ID}/release`]: refusal("payout_not_held_by_an_outflow") },
  });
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
    [{ status: "confirmed", _undone: true, _payment_reorged: true, _chain_code: "tron" }, [false, false]], // it may land again
    [{ status: "confirmed", _undone: true, _payment_reorged: true, _chain_code: "ethereum" }, [false, true]],
    // Its own transaction: only on EVM and Tron can the backend prove it dead. One that landed again as a failure ends.
    [{ status: "confirmed", _undone: true, _off_chain: true, _chain_code: "ethereum" }, [false, true]],
    [{ status: "confirmed", _undone: true, _off_chain: true, _chain_code: "tron" }, [false, true]],
    [{ status: "confirmed", _undone: true, _off_chain: true, _chain_code: "bitcoin" }, [false, false]],
    [{ status: "confirmed", _undone: true, _off_chain: true, _chain_code: "solana" }, [false, false]],
    [{ status: "confirmed", _undone: true, _off_chain: true, _chain_code: "xrpl" }, [false, false]],
    [{ status: "confirmed", _undone: true, _off_chain: false, _chain_code: "xrpl" }, [false, true]],
    [{ status: "failed" }, [false, false]],
  ] as const) {
    assert.deepEqual(await drawnFor([END], fields), offered, JSON.stringify(fields));
    assert.deepEqual(await drawnFor([], fields), [false, false], `without the key ${JSON.stringify(fields)}`);
  }
});

test("on EVM a payout whose payment a reorg took says to look for another payment first", async () => {
  const page = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "confirmed", _undone: true, _payment_reorged: true, _chain_code: "ethereum" }),
    routes: shortfall({}),
  });
  assert.match(page.text(), /if nothing else has paid it since, and nothing can, end it as not paid/);
});

test("a stuck payout's page opens its Details for every role; a new one's stay closed", async () => {
  const fresh = new Date().toISOString();
  for (const [fields, read, open] of [
    [{ status: "queued", created_at: fresh }, {}, "false"],
    [{ status: "confirmed", created_at: HOUR_AGO }, {}, "false"],
    [{ status: "queued", created_at: HOUR_AGO }, {}, "true"],
    [{ status: "queued", created_at: fresh }, { waiting_reason: "needs_operator" }, "true"],
    [{ status: "broadcast", created_at: fresh }, { needs_operator: false }, "false"],
    [{ status: "broadcast", created_at: fresh }, { needs_operator: true }, "true"],
    [{ status: "confirming", created_at: fresh, last_error: "settlement_refused" }, {}, "true"],
    [{ status: "needs_approval", created_at: fresh }, HELD, "true"],
    [{ status: "queued", created_at: fresh }, { held_by: [EARLIER] }, "true"],
    [{ status: "needs_approval", created_at: HOUR_AGO }, {}, "false"], // it waits for Approve or Reject
    [{ status: "confirmed", created_at: fresh, _undone: true }, {}, "true"],
  ] as const) {
    for (const keys of [[SHOW, END], [SHOW]]) {
      const page = await mountPage("pages/WithdrawalDetail.vue", {
        keys,
        params: { id: ID },
        adminForth: payout(fields),
        routes: shortfall(read),
      });
      assert.equal(button(page, "Details")!.attributes("aria-expanded"), open, JSON.stringify([keys, fields, read]));
    }
  }
});

test("a sent payout that waits for a person says so, and names whom to ask to a viewer who cannot end it", async () => {
  const ask = /ask someone who may end a stuck payout \(custom:withdrawals\.end\)/;
  const shown = async (keys: string[], fields: Record<string, unknown>, read: unknown) => {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, ...keys],
      params: { id: ID },
      adminForth: payout({ created_at: new Date().toISOString(), ...fields }),
      routes: shortfall(read),
    });
    return page.text();
  };
  for (const keys of [[END], []]) {
    const text = await shown(keys, { status: "broadcast" }, { needs_operator: true });
    assert.match(text, /Sent\s*Waiting for an operator/);
    assert.equal(ask.test(text), keys.length === 0, text);
  }
  assert.doesNotMatch(await shown([], { status: "broadcast" }, {}), ask, "a payout on its way asks for nobody");
  assert.match(await shown([], { status: "confirmed", _undone: true }, {}), ask);
  const reorged = { status: "confirmed", _undone: true, _off_chain: true, _chain_code: "bitcoin" };
  for (const keys of [[END], []]) {
    const text = await shown(keys, reorged, {});
    assert.match(text, /If no block holds it, ask whoever owns the deployment's funds/);
    assert.doesNotMatch(text, ask, "nobody can end it here");
  }
});

test("beside a transfer that looks like the payout, its case is a link only for a viewer who may open it", async () => {
  for (const [keys, linked] of [
    [["custom:withdrawals.approve"], false],
    [["custom:balances.read"], false],
    [["custom:balances.read", "outbound_reconciliation_cases:list"], true],
  ] as const) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, ...keys],
      params: { id: ID },
      adminForth: payout({ status: "queued", created_at: HOUR_AGO }),
      routes: shortfall(HELD),
    });
    assert.match(page.text(), /Looks paid by/);
    assert.equal(page.text().includes("Its case"), linked, keys.join());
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

  // A failed payout's transaction that has not arrived paid nothing.
  none.unmount();
  const earlier = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "queued", created_at: HOUR_AGO }),
    routes: shortfall(MAY_ARRIVE),
  });
  await decide(earlier, PAID, "sent by hand", { confirm: "It paid this payout" });
  assert.deepEqual(posted(), [], "the hash of a transaction that has not arrived was filled in");
});

test("ending or rejecting a payout beside an earlier one that may still arrive says so, and sends its hash only once ticked", async () => {
  for (const { door, confirm, keys, status, path, body } of [
    {
      door: UNPAID,
      confirm: "End as not paid",
      keys: [SHOW, END],
      status: "queued",
      path: "fail",
      body: { checked_not_paid: true },
    },
    {
      door: "Reject",
      confirm: "Reject",
      keys: [SHOW, "custom:withdrawals.approve"],
      status: "needs_approval",
      path: "reject",
      body: {},
    },
  ]) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys,
      params: { id: ID },
      adminForth: payout({ status, created_at: HOUR_AGO }),
      routes: { ...shortfall(MAY_ARRIVE), [`POST /withdrawals/${ID}/${path}`]: { body: {} } },
    });
    await button(page, door)!.trigger("click");
    await settle();
    assert.match(
      openDialog().text(),
      /An earlier payout of this amount to this address may still arrive\.\s+If you also pay by hand,\s+the\s+customer\s+may\s+be\s+paid\s+twice/,
    );
    assert.doesNotMatch(openDialog().text(), /The chain shows a transfer|This transaction paid it/);
    await openDialog().find('input[type="text"]').setValue("a duplicate");
    const [earlier, checked] = openDialog().findAll('input[type="checkbox"]');
    await checked?.setValue(true);
    assert.equal(button(openDialog(), confirm)!.attributes("disabled"), "", `${door}: the transaction is not ticked`);
    await earlier.setValue(true);
    const pressed = button(openDialog(), confirm)!;
    await (pressed.attributes("type") === "submit"
      ? openDialog().find("form").trigger("submit")
      : pressed.trigger("click"));
    await settle();
    assert.deepEqual(posted(), [
      {
        route: `POST /withdrawals/${ID}/${path}`,
        body: { ...body, reason: "a duplicate", not_paid_by: ["cd".repeat(32)] },
      },
    ]);
    page.unmount();
  }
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

test("Approve says that a payout a transfer looks to have paid is queued and not sent", async () => {
  for (const held of [HELD, {}]) {
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, "custom:withdrawals.approve"],
      params: { id: ID },
      adminForth: payout({ status: "needs_approval" }),
      routes: shortfall(held),
    });
    await button(page, "Approve")!.trigger("click");
    const text = openDialog().text();
    assert.equal(/queued but not sent until you say\s+whether that transfer paid it/.test(text), held === HELD, text);
    assert.equal(/sent like any other payout/.test(text), held !== HELD, text);
    page.unmount();
  }
  const earlier = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:withdrawals.approve"],
    params: { id: ID },
    adminForth: payout({ status: "needs_approval" }),
    routes: shortfall(MAY_ARRIVE),
  });
  await button(earlier, "Approve")!.trigger("click");
  assert.match(
    openDialog().text(),
    /to this address may still arrive\.\s+Approved, this one is queued\s+but not sent\s+until the earlier one can no longer arrive/,
  );
  assert.doesNotMatch(openDialog().text(), /sent like any other payout|already paid/);
  earlier.unmount();
  const both = await mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, "custom:withdrawals.approve"],
    params: { id: ID },
    adminForth: payout({ status: "needs_approval" }),
    routes: shortfall({ ...HELD, held_by: [TRANSFER, EARLIER] }),
  });
  await button(both, "Approve")!.trigger("click");
  assert.match(openDialog().text(), /until the earlier one can no longer arrive/);
  assert.match(openDialog().text(), /already paid/, "the transfer that also holds it is not named");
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

test("a set-aside payout links to its page, which ends it; a sweep or a held payment has none and ends where it is listed", async () => {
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
  const HOLD = "b5b50000-0000-4000-8000-00000004ea01";
  const listed = (move_kind: string, keys: string[]) =>
    mountPage("components/SetAsideItems.vue", {
      keys: [SHOW, ...keys],
      props: { items: [{ ...item, move_kind, payment_hold_id: move_kind === "held_payment" ? HOLD : null }] },
      routes: { [`POST /withdrawals/${ID}/fail`]: { body: { status: "failed" } } },
    });
  const own = await listed("payout", [END]);
  assert.equal(drawn(own, UNPAID), false);
  assert.ok(own.html().includes(`/resource/withdrawals/show/${ID}`));
  assert.equal(drawn(await listed("sweep", []), UNPAID), false);
  const held = await listed("held_payment", [END]);
  assert.match(held.text(), /Held payment set aside/);
  assert.equal(held.html().includes("/resource/withdrawals/show/"), false);
  await button(held, UNPAID)!.trigger("click");
  await settle();
  assert.match(openDialog().text(), /End this held payment as not paid\?.*the merchant is told/s);
  assert.deepEqual([openDialog().text().includes(HOLD), openDialog().text().includes(ID)], [true, false]);
  held.unmount();
  const sweep = await listed("sweep", [END]);
  assert.equal(sweep.html().includes("/resource/withdrawals/show/"), false, "a sweep links to a page it has not");
  await button(sweep, UNPAID)!.trigger("click");
  await settle();
  assert.match(openDialog().text(), /End this sweep as not paid\?/);
  assert.doesNotMatch(openDialog().text(), /payout|merchant/i);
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

const FILL = "Fill empty nonce";
const TOP_UP = "b5b50000-0000-4000-8000-0000000000e1";
const NONCES = {
  withdrawal_id: ID,
  kind: "payout",
  nonce: "8",
  empty_nonce: "7",
  treasury: "0x52908400098527886E0F7030069857D2E4169EE7",
  fill_nonce: null,
  fill_status: null,
  fill_refusal_code: null,
};
const waitsAt = (nonce_gap: unknown, fields: Record<string, unknown> = {}, answer = {}) =>
  mountPage("pages/WithdrawalDetail.vue", {
    keys: [SHOW, END],
    params: { id: ID },
    adminForth: payout({ status: "broadcast", created_at: HOUR_AGO, ...fields }),
    routes: { ...shortfall({ nonce_gap }), [`POST /withdrawals/${TOP_UP}/fill-nonce-gap`]: answer },
  });

test("Fill empty nonce is drawn on a stuck payout above an empty nonce, and on no other", async () => {
  assert.equal(drawn(await waitsAt(NONCES), FILL), true);
  assert.equal(drawn(await waitsAt({ ...NONCES, empty_nonce: null }), FILL), false, "no nonce is empty");
  assert.equal(drawn(await waitsAt(null), FILL), false, "no transaction waits on a nonce");
  const fresh = await waitsAt(NONCES, { created_at: new Date().toISOString() });
  await button(fresh, "Details")!.trigger("click");
  assert.equal(drawn(fresh, FILL), false, "a payout just sent is on its way");
});

test("Fill empty nonce says whose nonce it is, what is sent and that it is final, and posts to the transaction that waits", async () => {
  const refused = {
    status: 409,
    body: { error: { code: "fill_already_requested", message: "A fill of nonce 6 is already requested." } },
  };
  const page = await waitsAt({ ...NONCES, withdrawal_id: TOP_UP, kind: "gas_top_up" }, { status: "queued" }, refused);
  await button(page, FILL)!.trigger("click");
  await settle();
  const text = openDialog().text();
  assert.match(text, new RegExp(`Waiting gas top-up\\s*${TOP_UP}`));
  assert.match(text, /explorer that is not your node: its next nonce must be this one/);
  assert.match(text, /a transfer of nothing from the treasury to itself/);
  assert.match(text, /the treasury pays the fee\. A sent transfer cannot be taken back/);
  const [nonce, reason] = openDialog().findAll('input[type="text"]');
  assert.equal((nonce.element as HTMLInputElement).value, "7");
  await reason.setValue("the explorer shows 6 as the next nonce");
  await nonce.setValue("");
  assert.equal(button(openDialog(), "Fill nonce")!.attributes("disabled"), "", "offered without a nonce");
  await nonce.setValue("6");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /withdrawals/${TOP_UP}/fill-nonce-gap`,
      body: { nonce: "6", reason: "the explorer shows 6 as the next nonce" },
    },
  ]);
  assert.match(refusalShown(), /^A fill of nonce 6 is already requested\./);
});

test("a door on the payout's page shows its answer until the person closes it, though the payout moved under it", async () => {
  for (const { door, path, result, state } of [
    { door: FILL, path: `${TOP_UP}/fill-nonce-gap`, result: /^Asked\. Fiatless signs it/, state: "broadcast" },
    { door: "This transaction paid it", path: `${ID}/paid-by`, result: /The payout is confirmed/, state: "confirmed" },
    { door: UNPAID, path: `${ID}/fail`, result: /It ends as failed/, state: "failed" },
  ]) {
    const record = { id: ID, amount: "0.0085", _asset_symbol: "BTC", status: "broadcast", created_at: HOUR_AGO };
    const waits = { body: { nonce_gap: { ...NONCES, withdrawal_id: TOP_UP } as unknown } };
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: [SHOW, END],
      params: { id: ID },
      adminForth: () => ({ data: [{ ...record }] }),
      routes: { [`GET /withdrawals/${ID}/shortfall`]: waits, [`POST /withdrawals/${path}`]: {} },
    });
    await button(page, door)!.trigger("click");
    await settle();
    const tick = openDialog().find('input[type="checkbox"]');
    if (tick.exists()) await tick.setValue(true);
    for (const field of openDialog().findAll('input[type="text"]')) await field.setValue("7".repeat(64));
    record.status = state;
    waits.body = { nonce_gap: { ...NONCES, empty_nonce: null, fill_nonce: "7", fill_status: "requested" } };
    await openDialog().find("form").trigger("submit");
    await settle();
    window.dispatchEvent(new Event("online"));
    await new Promise((later) => setTimeout(later, 300));
    await settle();
    assert.equal(posted().length, 1, door);
    assert.match(openDialog().find('[role="status"]').text(), result, door);
    await button(openDialog(), /^Close$/)!.trigger("click");
    await settle();
    assert.equal(drawn(page, door), false, `${door}: the page took what the door did once it closed`);
    page.unmount();
  }
});

test("the payout's page says what the fill asked for did", async () => {
  for (const [fields, says] of [
    [
      { fill_status: "requested", empty_nonce: null },
      /Fiatless fills the treasury's empty nonce 7\. The payout lands behind it/,
    ],
    [
      { fill_status: "refused", fill_refusal_code: "nonce_already_taken" },
      /Nonce 7 was not filled: another transaction already took it/,
    ],
    [
      { fill_status: "refused", fill_refusal_code: "lower_nonce_empty" },
      /Nonce 7 was not filled: a lower nonce is empty too\. Fill that one first/,
    ],
    [
      { fill_status: "refused", fill_refusal_code: "payment_at_nonce_reorged" },
      /Nonce 7 is not filled: it is the nonce of a payment a reorg took\. Follow the runbook/,
    ],
    [
      { fill_status: "signed", fill_refusal_code: "payment_at_nonce_reorged", empty_nonce: null },
      /Nonce 7 is not filled: it is the nonce of a payment a reorg took\. Follow the runbook/,
    ],
  ] as const)
    assert.match((await waitsAt({ ...NONCES, fill_nonce: "7", ...fields })).text(), says);
  assert.doesNotMatch((await waitsAt(NONCES)).text(), /was not filled|Fiatless fills/);
});
