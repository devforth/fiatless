import { button, decide, drawn, mountPage, openDialog, posted, refusalShown, settle } from "../standin/mount.js";

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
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

test("a case dialog's close button keeps its 44 px beside a title that wraps", () => {
  const dialog = readFileSync(new URL("../components/CaseDialog.vue", import.meta.url), "utf8");
  assert.match(dialog, /\n\.case-dialog-x \{\s*flex: none;\s*\}/);
});

test("a payout's case that waits for a person draws no button, only a link to the payout for whoever may open it", async () => {
  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "withdrawals:show", "custom:withdrawals.end"],
    adminForth: reconciliation([waitingCase]),
  });
  const link = page.findAll("a").find((found) => found.text().startsWith("Open payout"));
  assert.match(link?.attributes("href") ?? "", new RegExp(`/resource/withdrawals/show/${waitingCase.withdrawal_id}$`));
  assert.equal(drawn(page, /^(Fail payout|Resolve|It was not paid|This transaction paid it)/), false);
  const without = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION],
    adminForth: reconciliation([waitingCase]),
  });
  assert.ok(without.text().includes("Payout b5b50000"), "the case is listed");
  assert.equal(without.text().includes("Open payout"), false);
});

test("a held payment's case is ended by its send's id and names the payment's own", async () => {
  const hold = "b5b50000-0000-4000-8000-00000004ea01";
  const id = waitingCase.withdrawal_id;
  const page = await mountPage("pages/Cases.vue", {
    keys: [RECONCILIATION, "withdrawals:show", "custom:withdrawals.end"],
    adminForth: reconciliation([{ ...waitingCase, _move_kind: "held_payment", _payment_hold_id: hold }]),
    routes: { [`POST /withdrawals/${id}/fail`]: { body: { status: "failed" } } },
  });
  await button(page, "It was not paid")!.trigger("click");
  await settle();
  assert.match(openDialog().text(), /End this held payment as/);
  assert.deepEqual([openDialog().text().includes(hold), openDialog().text().includes(id)], [true, false]);
  await openDialog().find('input[type="checkbox"]').setValue(true);
  await openDialog().find('input[type="text"]').setValue("another transaction took its nonce");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(
    posted().map((call) => call.route),
    [`POST /withdrawals/${id}/fail`],
  );
  page.unmount();
});

test("a sweep's or a gas top-up's case that waits for a person is ended where it is listed, only with the key", async () => {
  const id = waitingCase.withdrawal_id;
  for (const _move_kind of ["sweep", "gas_top_up"]) {
    const listed = (keys: string[]) =>
      mountPage("pages/Cases.vue", {
        keys: [RECONCILIATION, "withdrawals:show", ...keys],
        adminForth: reconciliation([{ ...waitingCase, _move_kind }]),
        routes: { [`POST /withdrawals/${id}/fail`]: { body: { status: "failed" } } },
      });
    const without = await listed([]);
    assert.equal(drawn(without, "It was not paid"), false);
    const page = await listed(["custom:withdrawals.end"]);
    assert.equal(page.text().includes("Open payout"), false, "links to a page it has not");
    await button(page, "It was not paid")!.trigger("click");
    await settle();
    assert.match(openDialog().text(), _move_kind === "sweep" ? /End this sweep as/ : /End this gas top-up as/);
    assert.doesNotMatch(openDialog().text(), /payout|merchant/i, "no merchant hears of it");
    await openDialog().find('input[type="checkbox"]').setValue(true);
    await openDialog().find('input[type="text"]').setValue("another transaction took its nonce");
    await openDialog().find("form").trigger("submit");
    await settle();
    assert.deepEqual(posted(), [
      {
        route: `POST /withdrawals/${id}/fail`,
        body: { checked_not_paid: true, not_paid_by: [], reason: "another transaction took its nonce" },
      },
    ]);
    page.unmount();
  }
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

const ALARM = "b5b50000-0000-4000-8000-0000000000b2";
const credited = (id: string, amount: string, gap_after: string) => ({
  id,
  amount,
  tx_hash: null,
  at: "2026-12-01T10:00:00Z",
  gap_after,
});
const EXACT = credited("b5b50000-0000-4000-8000-0000000000c2", "0.5", "0");
const LARGER = credited("b5b50000-0000-4000-8000-0000000000c3", "0.8", "0.3");
const SMALLER = credited("b5b50000-0000-4000-8000-0000000000c4", "0.2", "-0.3");

const alarmed = (
  credits: unknown[],
  answer: { status?: number; body?: unknown } = {},
  keys = [CREDIT_KEY],
  lost: string | null = null,
  // The alarm's own row: a test changes it under the page.
  delta = { now: "-0.5" },
) =>
  mountPage("pages/Cases.vue", {
    keys: ["deposit_gaps:list", "deposit_gaps:show", ...keys],
    query: { tab: "gaps" },
    adminForth: (request: { body?: any }) => ({
      data:
        request.body?.resourceId === "deposit_gaps"
          ? [
              {
                id: ALARM,
                kind: "ledger_above_chain",
                status: "open",
                delta: delta.now,
                symbol: "ETH",
                customer: "acme-77",
              },
            ]
          : [],
    }),
    routes: {
      [`GET /deposit-gaps/${ALARM}/outflow`]: { body: { kind: "ledger_counts_more", tx_hash: null, lost, credits } },
      [`POST /deposit-gaps/${ALARM}/reverse-credit`]: answer,
    },
  });
const CREDIT_KEY = "custom:deposit_gaps.credit";
const TAKE_BACK = /^Take back credit/;

test("Take back credit is drawn beside the alarm that the ledger counts more, only with its key and a credit to take back", async () => {
  assert.equal(drawn(await alarmed([EXACT]), TAKE_BACK), true);
  assert.equal(drawn(await alarmed([]), TAKE_BACK), false);
  assert.equal(drawn(await alarmed([EXACT], {}, []), TAKE_BACK), false);
});

test("Take back credit names what the next comparison finds, that it is final, and posts the credit and the excess shown", async () => {
  for (const [credits, says] of [
    [[EXACT], /The case then closes by itself/],
    [
      [LARGER],
      /A deposit gap of 0\.3 ETH then opens .* If it is smaller and no payment was recorded since, money may have left the address: do not credit it/,
    ],
    [[SMALLER], /A case of 0\.3 ETH stays/],
  ] as const) {
    const page = await alarmed([...credits]);
    await button(page, TAKE_BACK)!.trigger("click");
    await settle();
    const text = openDialog().text();
    assert.match(text, says);
    assert.match(text, /goes back whole and the merchant is told/);
    assert.doesNotMatch(text, /by the (address's )?readings/i, "nothing left by the readings");
    assert.match(text, /cannot be undone here/);
    assert.equal(openDialog().find("select").exists(), false, "one credit asks for no choice");
    page.unmount();
  }
  const refused = { status: 409, body: { error: { code: "gap_changed", message: "The gap changed. Look again." } } };
  const page = await alarmed([EXACT, LARGER], refused);
  await button(page, TAKE_BACK)!.trigger("click");
  await settle();
  await openDialog().find("select").setValue(LARGER.id);
  assert.match(openDialog().text(), /A deposit gap of 0\.3 ETH/);
  await openDialog().find('input[type="text"]').setValue("it covered two transfers");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /deposit-gaps/${ALARM}/reverse-credit`,
      body: { credit_id: LARGER.id, expected_excess: "0.5", reason: "it covered two transfers" },
    },
  ]);
  assert.match(refusalShown(), /^The gap changed\. Look again\./);
});

test("Take back credit says how much left by the readings, and that taking the whole excess back closes the case over it", async () => {
  const page = await alarmed([EXACT], {}, [CREDIT_KEY], "0.4");
  await button(page, TAKE_BACK)!.trigger("click");
  await settle();
  const text = openDialog().text();
  assert.match(text, /Left by the readings\s*0\.4 ETH/);
  assert.match(text, /By the address's readings 0\.4 ETH left it in no recorded transaction\./);
  assert.match(text, /The case then closes, and no alarm shows that loss any more\./);
});

test("Take back credit offers no credit above the excess while money left by the readings: the door refuses it", async () => {
  const page = await alarmed([EXACT, LARGER], {}, [CREDIT_KEY], "0.4");
  await button(page, TAKE_BACK)!.trigger("click");
  await settle();
  await openDialog().find('input[type="text"]').setValue("the explorer shows no outflow");
  const offered = () => button(openDialog(), "Take back")!.attributes("disabled") === undefined;
  assert.equal(offered(), true, "the whole excess stays the way out for a wrong answer");
  await openDialog().find("select").setValue(LARGER.id);
  assert.equal(offered(), false);
  assert.match(openDialog().text(), /would hide that, so it cannot be taken back: look for the outflow/);
  assert.doesNotMatch(openDialog().text(), /A deposit gap of|goes back whole/);
});

test("Take back credit keeps the case it was opened with while the list re-reads under it", async () => {
  const credits = [EXACT, LARGER];
  const delta = { now: "-0.5" };
  const changed = { status: 409, body: { error: { code: "gap_changed", message: "The gap changed. Look again." } } };
  const page = await alarmed(credits, changed, [CREDIT_KEY], null, delta);
  await button(page, TAKE_BACK)!.trigger("click");
  await settle();
  await openDialog().find("select").setValue(LARGER.id);
  await openDialog().find('input[type="text"]').setValue("it covered two transfers");
  // Somebody else took the larger credit back, and the next comparison read another excess.
  credits.pop();
  delta.now = "-0.2";
  window.dispatchEvent(new Event("online"));
  await new Promise((done) => setTimeout(done, 300));
  await settle();
  assert.match(page.text(), /−0\.2 ETH/, "the list under the dialog was read again");
  assert.match(openDialog().text(), /Above the chain\s*0\.5 ETH/);
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted().at(-1)?.body, {
    credit_id: LARGER.id,
    expected_excess: "0.5",
    reason: "it covered two transfers",
  });
  assert.match(refusalShown(), /^The gap changed\. Look again\./);
});
