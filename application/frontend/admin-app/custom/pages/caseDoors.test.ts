import { button, decide, drawn, mountPage, openDialog, posted, refusalShown, sent, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const CASE = "b5b50000-0000-4000-8000-0000000000c1";
const INCIDENT = "b5b50000-0000-4000-8000-0000000000d1";
const RECONCILIATION = "outbound_reconciliation_cases:list";
const waitingCase = {
  id: CASE,
  withdrawal_id: "b5b50000-0000-4000-8000-000000000001",
  status: "operator_attention",
  attention_reason_code: "broadcast_outcome_unknown",
  created_at: new Date().toISOString(),
};
// The Outgoing tab's reconciliation cases; every other AdminForth read is empty.
const reconciliation = (rows: unknown[]) => (request: { body?: any }) => ({
  data: request.body?.resourceId === "outbound_reconciliation_cases" ? rows : [],
});
const outside = {
  id: INCIDENT,
  kind: "outside_outflow",
  amount: "-0.05",
  symbol: "ETH",
  tx_hash: "0x" + "cd".repeat(32),
  detected_at: new Date().toISOString(),
};
const incidents = { "GET /treasury-incidents?state=open": { body: { incidents: [outside] } } };

test("Resolve is offered on a case that waits for a person, and only with the resolve key", async () => {
  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:cases.resolve"],
    adminForth: reconciliation([waitingCase]),
  });
  assert.ok(drawn(page, /^Resolve,/));
  const without = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION],
    adminForth: reconciliation([waitingCase]),
  });
  assert.ok(without.text().includes("Payout b5b50000"), "the case is listed");
  assert.equal(drawn(without, /^Resolve,/), false);
});

test("Resolve posts what the chain shows and the reason to the case's resolve route, and shows a refusal in words", async () => {
  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:cases.resolve"],
    adminForth: reconciliation([waitingCase]),
    routes: {
      [`POST /cases/${CASE}/resolve`]: {
        status: 409,
        body: { error: { code: "case_not_awaiting_operator", message: "x" } },
      },
    },
  });
  await decide(page, /^Resolve,/, "the payout is in block 812", { choose: "It is on chain", confirm: "Resolve" });
  assert.deepEqual(posted(), [
    { route: `POST /cases/${CASE}/resolve`, body: { outcome: "resolved", reason: "the payout is in block 812" } },
  ]);
  assert.equal(refusalShown(), "Nothing changed: automation still owns this case. Reload the page.");
});

test("Was this a payout? answers No only with the send key, and No ends the hold on the payouts the transfer pays", async () => {
  const keys = [RECONCILIATION, "custom:balances.read", "custom:treasury_incidents.acknowledge"];
  const asked = async (more: string[]) => {
    const page = await mountPage("pages/Cases.vue", {
      keys: [...keys, ...more],
      query: { tab: "treasury" },
      adminForth: reconciliation([]),
      routes: {
        ...incidents,
        [`POST /treasury-incidents/${INCIDENT}/acknowledge`]: {
          status: 409,
          body: { error: { code: "incident_closed", message: "This incident is already acknowledged." } },
        },
      },
    });
    await button(page, /^Acknowledge,/)!.trigger("click");
    return page;
  };
  await asked([]);
  const answers = openDialog().find('[role="group"][aria-label="Was this a payout?"]');
  assert.deepEqual(
    answers.findAll("button").map((found) => found.text()),
    ["Not sure", "Yes"],
  );

  const page = await asked(["custom:payouts.release_repeated"]);
  assert.equal(openDialog().find('[role="group"][aria-label="Was this a payout?"]').findAll("button").length, 3);
  await decide(page, /^Acknowledge,/, "it paid our own cold wallet", { choose: "No", confirm: "Acknowledge" });
  assert.deepEqual(posted(), [
    {
      route: `POST /treasury-incidents/${INCIDENT}/acknowledge`,
      body: { reason: "it paid our own cold wallet", paid_no_payout: true },
    },
  ]);
  assert.equal(refusalShown(), "This incident is already acknowledged. (incident_closed)");
});

test("Acknowledge is offered only with its key, and an answer of Not sure keeps the payouts waiting", async () => {
  const without = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:balances.read"],
    query: { tab: "treasury" },
    adminForth: reconciliation([]),
    routes: incidents,
  });
  assert.ok(without.text().includes("ETH"), "the incident is listed");
  assert.equal(drawn(without, /^Acknowledge,/), false);

  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:balances.read", "custom:treasury_incidents.acknowledge"],
    query: { tab: "treasury" },
    adminForth: reconciliation([]),
    routes: { ...incidents, [`POST /treasury-incidents/${INCIDENT}/acknowledge`]: { body: { ok: true } } },
  });
  await decide(page, /^Acknowledge,/, "a top-up from finance", { confirm: "Acknowledge" });
  assert.deepEqual(posted(), [
    { route: `POST /treasury-incidents/${INCIDENT}/acknowledge`, body: { reason: "a top-up from finance" } },
  ]);
});

test("Fail payout ends a payout whose nonce another transaction took: only with its key, once the person says that transaction did not pay it", async () => {
  const consumed = { ...waitingCase, attention_reason_code: "nonce_consumed_elsewhere" };
  const without = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:cases.resolve"],
    adminForth: reconciliation([consumed]),
  });
  assert.ok(without.text().includes("Payout b5b50000"), "the case is listed");
  assert.equal(drawn(without, /^Fail payout,/), false);

  const route = `POST /withdrawals/${waitingCase.withdrawal_id}/fail-consumed-nonce`;
  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "custom:withdrawals.fail_consumed_nonce"],
    adminForth: reconciliation([consumed]),
    routes: { [route]: { status: 409, body: { error: { code: "nonce_not_proven_consumed", message: "x" } } } },
  });
  await button(page, /^Fail payout,/)!.trigger("click");
  await settle();
  await openDialog().find('input[type="text"]').setValue("its nonce paid our own sweep");
  assert.equal(
    button(openDialog(), "Fail payout")!.attributes("disabled"),
    "",
    "offered before the person said the other transaction did not pay it",
  );
  await openDialog().find('[role="checkbox"]').trigger("click");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    { route, body: { reason: "its nonce paid our own sweep", consumer_is_not_this_payout: true } },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing changed: no confirmed block proves yet that another transaction took this payout's nonce. Try again once it confirms.",
  );
});

test("Credit on a deposit gap's page: only with its key, once the amount is typed back, and it posts the reading it showed", async () => {
  const GAP = "b5b50000-0000-4000-8000-0000000000b1";
  const gap = {
    id: GAP,
    kind: "deposit_gap",
    status: "open",
    delta: "0.5",
    symbol: "ETH",
    customer: "acme-77",
    position: 812,
  };
  const without = await mountPage("components/CreditDepositGap.vue", {
    keys: ["deposit_gaps:show"],
    props: { record: gap },
  });
  assert.equal(drawn(without, /^Credit/), false);

  const page = await mountPage("components/CreditDepositGap.vue", {
    keys: ["deposit_gaps:show", "custom:deposit_gaps.credit"],
    props: { record: gap },
    routes: {
      [`POST /deposit-gaps/${GAP}/credit`]: { status: 409, body: { error: { code: "gap_changed", message: "x" } } },
    },
  });
  await button(page, /^Credit/)!.trigger("click");
  await settle();
  const [reason, , typed] = openDialog().findAll('input[type="text"]');
  await reason.setValue("the decoder missed a multicall");
  await typed.setValue("0.05");
  assert.equal(
    button(openDialog(), "Credit")!.attributes("disabled"),
    "",
    "offered for an amount that was not typed back",
  );
  await typed.setValue("0.5");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /deposit-gaps/${GAP}/credit`,
      body: { expected_delta: "0.5", reason: "the decoder missed a multicall", tx_hash: "", typed_amount: "0.5" },
    },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing was credited: the gap or the ledger changed since it was read, or is still changing. Review it after the next comparison.",
  );
});

test("Decide on a transaction's page: its review is read only with its key, and a decision posts what the review showed", async () => {
  const TX = "b5b50000-0000-4000-8000-0000000000c9";
  const ASSET = "b5b50000-0000-4000-8000-0000000000a9";
  const path = `/transactions/${TX}/unrequested-arrivals`;
  const review = {
    arrivals: [
      {
        chain_asset_id: ASSET,
        symbol: "USDC",
        incidents: 3,
        amount: "30",
        review: "0123456789abcdef",
        shared: 0,
        shared_amount: "0",
      },
    ],
  };
  const without = await mountPage("components/PaymentArrivals.vue", {
    keys: ["chain_transactions:show"],
    props: { record: { id: TX } },
    routes: { [`GET ${path}`]: { body: review } },
  });
  assert.deepEqual(
    [drawn(without, /^Decide/), sent.length],
    [false, 0],
    "the review was read or offered without the key",
  );

  const page = await mountPage("components/PaymentArrivals.vue", {
    keys: ["chain_transactions:show", "custom:unrequested_arrivals.decide"],
    props: { record: { id: TX } },
    routes: {
      [`GET ${path}`]: { body: review },
      [`POST ${path}`]: {
        status: 409,
        body: { error: { code: "review_changed", message: "a payment now shares an address" } },
      },
    },
  });
  await button(page, /^Decide/)!.trigger("click");
  await settle();
  await button(openDialog(), "Dismiss")!.trigger("click");
  await openDialog().find('input[type="text"]').setValue("the merchant refunds them itself");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST ${path}`,
      body: {
        chain_asset_id: ASSET,
        decision: "dismiss",
        incidents: 3,
        amount: "30",
        review: "0123456789abcdef",
        reason: "the merchant refunds them itself",
      },
    },
  ]);
  assert.equal(refusalShown(), "Nothing was decided: a payment now shares an address");
});
