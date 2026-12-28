import { button, decide, drawn, mountPage, openDialog, posted, refusalShown, sent, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const ID = "5b0f6c1e-7a52-4f0b-9c3d-2e8a41d7f690";
const LIST = "GET /held-payments?filter=all&cursor=";
const ANSWER = ["withdrawals:list", "custom:withdrawals.approve"];
const TRON = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew";
const payment = (fields: Record<string, unknown> = {}) => ({
  id: ID,
  status: "waiting",
  reason: null,
  restored: false,
  amount: "5.0000",
  symbol: "USDT",
  native: false,
  customer: "8842",
  network: "Tron",
  network_kind: "MAINNET",
  chain: "tron",
  at: new Date(Date.now() - 3 * 60 * 60 * 1000).toISOString(),
  confirmed: true,
  tx_hash: "ab".repeat(32),
  tx_url: null,
  destination: null,
  ...fields,
});
const open = (rows: unknown[], keys = ANSWER, more: Record<string, { status?: number; body?: unknown }> = {}) =>
  mountPage("pages/HeldPayments.vue", { keys, routes: { [LIST]: { body: { rows, next: null } }, ...more } });

test("only a payment that waits and is on the chain has buttons, and only for a role that may answer", async () => {
  const buttons = async (fields: Record<string, unknown>, keys?: string[]) => {
    const page = await open([payment(fields)], keys);
    return ["Release", "Send…", "Approve…"].filter((name) => drawn(page, name));
  };
  const destination = { address: TRON, tag: null };
  assert.deepEqual(await buttons({}), ["Release", "Send…"]);
  assert.deepEqual(await buttons({ status: "needs_approval", destination }), ["Release", "Approve…"]);
  // A role that may not read the address approves nothing it cannot see.
  assert.deepEqual(await buttons({ status: "needs_approval" }), ["Release"]);
  assert.deepEqual(await buttons({ confirmed: false }), []);
  assert.deepEqual(await buttons({}, ["withdrawals:list"]), []);
  for (const status of ["sending", "returned", "released"])
    assert.deepEqual(await buttons({ status, destination }), []);
});

test("Release posts the status the person saw, and the list is read again once its dialog closes", async () => {
  const page = await open([payment()], ANSWER, { [`POST /held-payments/${ID}/release`]: { body: {} } });
  await decide(page, "Release", "the check passed");
  assert.deepEqual(posted(), [
    { route: `POST /held-payments/${ID}/release`, body: { status: "waiting", reason: "the check passed" } },
  ]);
  const reads = () => sent.filter((request) => request.route === LIST).length;
  assert.match(openDialog().text(), /Released/);
  assert.equal(reads(), 1, "the row left under its own dialog");
  await button(openDialog(), "Close")!.trigger("click");
  await settle();
  assert.equal(reads(), 2);
});

test("Release says when money has already left and the merchant's own record decides about the credit", async () => {
  const said = async (fields: Record<string, unknown>) => {
    const page = await open([payment(fields)]);
    await button(page, "Release")!.trigger("click");
    await settle();
    const text = openDialog().text();
    page.unmount();
    return text;
  };
  const credited = await said({ reason: "token_refused" });
  assert.match(credited, /The token refused it/);
  assert.match(credited, /next sweep takes what is still at the customer's address to the treasury/);
  const mayHaveLeft = /money may have left .* look on the chain first/;
  for (const [fields, why, left] of [
    [
      { reason: "money_already_left" },
      /Money left the address/,
      /Money has already left the customer's address, this payment's or another one's/,
    ],
    [{ reason: "restored", restored: true }, /A backup was restored/, mayHaveLeft],
    [{ reason: "token_refused", restored: true }, /The token refused it/, mayHaveLeft],
  ] as const) {
    const text = await said(fields);
    assert.match(text, why);
    assert.match(text, left);
    assert.match(text, /its own record of the payment decides about the credit/);
    assert.doesNotMatch(text, /next sweep/);
  }
});

test("Send… waits for an address and asks an XRPL payment's tag", async () => {
  const path = `/held-payments/${ID}/send` as const;
  const tron = await open([payment()], ANSWER, { [`POST ${path}`]: { body: {} } });
  await button(tron, "Send…")!.trigger("click");
  await settle();
  const fields = () => openDialog().findAll('input[type="text"]');
  assert.equal(fields().length, 2, "an address and a reason");
  await fields()[1].setValue("the customer asked for it back");
  assert.notEqual(button(openDialog(), "Send")!.attributes("disabled"), undefined, "ready with no address");
  tron.unmount();

  const xrpl = await open([payment({ chain: "xrpl", symbol: "XRP" })], ANSWER, { [`POST ${path}`]: { body: {} } });
  await button(xrpl, "Send…")!.trigger("click");
  await settle();
  await fields()[0].setValue("rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe");
  await fields()[1].setValue("7");
  await fields()[2].setValue("the customer asked for it back");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST ${path}`,
      body: {
        status: "waiting",
        address: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
        tag: "7",
        reason: "the customer asked for it back",
      },
    },
  ]);
});

test("a send of the network's own coin says what it takes out of the amount, and a token's says nothing of it", async () => {
  for (const [fields, less] of [
    [{}, ""],
    [{ native: true, symbol: "TRX" }, ", less the network fee"],
    [{ native: true, symbol: "SOL", chain: "solana" }, ""],
    [{ native: true, symbol: "XRP", chain: "xrpl" }, ", less the network fee and any reserve the account must keep"],
  ] as const) {
    for (const waits of [{}, { status: "needs_approval", destination: { address: TRON, tag: null } }]) {
      const page = await open([payment({ ...fields, ...waits })]);
      await button(page, "destination" in waits ? "Approve…" : "Send…")!.trigger("click");
      await settle();
      assert.ok(openDialog().text().includes(`straight from the customer's address${less}. The payout`), less);
      page.unmount();
    }
  }
});

test("a refusal of an answer is written for the operator, not for the shop's developer", async () => {
  const refused = async (status: number, error: Record<string, unknown>) => {
    const page = await open([payment()], ANSWER, {
      [`POST /held-payments/${ID}/release`]: { status, body: { error: { message: "raw", ...error } } },
    });
    await decide(page, "Release", "the check passed");
    const said = refusalShown();
    page.unmount();
    return said;
  };
  assert.match(await refused(409, { code: "resource_conflict" }), /someone has already answered this payment/);
  assert.match(await refused(409, { code: "payment_not_confirmed" }), /reorganisation took this payment/);
  assert.match(
    await refused(422, { code: "destination_not_allowed", field: "destination.address" }),
    /belongs to Fiatless/,
  );
  assert.match(
    await refused(422, { code: "asset_unavailable" }),
    /payouts of this coin are off, or this install does not run the network/,
  );
  assert.match(await refused(503, { code: "service_unavailable" }), /Finish the recovery/);
  assert.match(await refused(400, { code: "invalid_request", field: "destination.address" }), /Check every character/);
  assert.match(await refused(400, { code: "invalid_request" }), /raw \(invalid_request\)/);
});

test("Approve… names the whole destination, in its dialog and in the code's", async () => {
  const listed: unknown[] = [];
  const covered: unknown[] = [];
  const modal = globalThis as { adminforthTwoFaModal?: unknown };
  modal.adminforthTwoFaModal = {
    async get2FaConfirmationResult(_title?: string, _verify?: unknown, content?: { items?: string[] }) {
      listed.push(content?.items);
      // An open native dialog would cover the code's.
      covered.push(document.querySelector("dialog[open]") !== null);
      await settle();
      throw "Cancel";
    },
  };
  try {
    const path = `/held-payments/${ID}/send`;
    const page = await open([payment({ status: "needs_approval", destination: { address: TRON, tag: 7 } })], ANSWER, {
      [`POST ${path}`]: { status: 428, body: { error: "Enter the code", code: "step_up_required" } },
    });
    await decide(page, "Approve…", "finance checked it", { confirm: "Send" });
    assert.deepEqual(posted()[0], {
      route: `POST ${path}`,
      body: { status: "needs_approval", address: TRON, tag: 7, reason: "finance checked it" },
    });
    assert.deepEqual(listed, [[`Send 5 USDT to ${TRON}, tag 7`]]);
    await settle();
    assert.deepEqual(covered, [false]);
    // The cancelled code brings the dialog back with its refusal.
    assert.match(openDialog().text(), new RegExp(TRON));
    assert.match(refusalShown(), /code/i);
  } finally {
    delete modal.adminforthTwoFaModal;
  }
});

test("a filter starts at its first page, and Next goes on after the last row shown", async () => {
  const next = `2026-12-28 10:00:00+00_${ID}`;
  const second = `GET /held-payments?${new URLSearchParams({ filter: "all", cursor: next })}`;
  const waiting = "GET /held-payments?filter=waiting&cursor=";
  const page = await open([payment()], ANSWER, {
    [LIST]: { body: { rows: [payment()], next } },
    [second]: { body: { rows: [payment()], next: null } },
    [waiting]: { body: { rows: [], next: null } },
  });
  await button(page, /next/i)!.trigger("click");
  await settle();
  await page
    .findAll('[role="radio"], [role="tab"], button')
    .find((found) => found.text() === "Waiting")!
    .trigger("click");
  await settle();
  assert.deepEqual(
    sent.map((request) => request.route),
    [LIST, second, waiting],
  );
  assert.match(page.text(), /No held payments/);
});
