import { button, mountPage, openDialog, settle } from "../standin/mount.js";
import { core } from "../standin/spa.js";

import assert from "node:assert/strict";
import { afterEach } from "node:test";
import test from "node:test";

const DEFAULT = "https://fiatless.devforth.io";
const OWN = "https://docs.example.test/fiatless";
// The docs base the server was started with, as the login panel's meta carries it.
const docsBase = (docs: string) => {
  core.config = { loginPageInjections: { panelHeader: [{ meta: { mode: "testnet", docs } }] } };
};
afterEach(() => {
  core.config = null;
});

type Found = Awaited<ReturnType<typeof mountPage>>;
const anchors = (found: Found | ReturnType<typeof openDialog>, selector: string) =>
  found.findAll(`${selector} a`).map((link) => ({
    text: link.text(),
    href: link.attributes("href"),
    target: link.attributes("target"),
    rel: link.attributes("rel"),
  }));
const opened = (href: string) => ({ text: href, href, target: "_blank", rel: "noopener noreferrer" });

test("a waiting payout's reason links its docs section on the docs base the console runs with", async () => {
  const ID = "b5b50000-0000-4000-8000-0000000000d1";
  const section = "/operate/alerts/payouts#payoutsoverthefeelimit";
  for (const [base, shown] of [
    [OWN, OWN],
    [null, DEFAULT],
  ] as const) {
    if (base) docsBase(base);
    else core.config = null;
    const page = await mountPage("pages/WithdrawalDetail.vue", {
      keys: ["withdrawals:show"],
      params: { id: ID },
      adminForth: {
        "/get_resource_data": {
          data: [
            { id: ID, status: "queued", amount: "1", _asset_symbol: "USDT", last_error: "network_fee_above_limit" },
          ],
        },
      },
      routes: { [`GET /withdrawals/${ID}/shortfall`]: { body: {} } },
    });
    await button(page, "Details")!.trigger("click");
    assert.deepEqual(anchors(page, ".payout-why"), [opened(`${shown}${section}`)], String(base));
    assert.match(page.find(".payout-why").text(), new RegExp(`the limit is raised \\(${shown}${section}\\)\\.$`));
    page.unmount();
  }
});

test("a door's refusal that names a docs section links it, and the rest stays words", async () => {
  docsBase(`${OWN}/`);
  const GAP = "b5b50000-0000-4000-8000-0000000000d2";
  const section = "/operate/alerts/deposits#ledgerabovechain";
  const message =
    "transaction 0xabc spent from the address and names no wallet, so the ledger never debited it; do not credit the " +
    `gap: see ${DEFAULT}${section}`;
  const page = await mountPage("components/CreditDepositGap.vue", {
    keys: ["deposit_gaps:show", "custom:deposit_gaps.credit"],
    props: { record: { id: GAP, kind: "deposit_gap", status: "open", delta: "0.5", symbol: "ETH" } },
    routes: {
      [`POST /deposit-gaps/${GAP}/credit`]: {
        status: 409,
        body: { error: { code: "unnamed_spend_at_address", message } },
      },
    },
  });
  await button(page, /^Credit/)!.trigger("click");
  await settle();
  const [reason, , typed] = openDialog().findAll('input[type="text"]');
  await reason.setValue("the decoder missed a multicall");
  await typed.setValue("0.5");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(anchors(openDialog(), '[role="alert"]'), [opened(`${OWN}${section}`)]);
  assert.equal(
    openDialog().find('[role="alert"]').text(),
    `${message.replace(DEFAULT, OWN)} (unnamed_spend_at_address)`,
  );
});

test("a failing task's own text links the docs section it names, and the small plan line opens on the same base", async () => {
  docsBase(OWN);
  const NET = "b5b50000-0000-4000-8000-0000000000e1";
  const error =
    "60s: no block finished inside the live scanner's 30s lease, so its node cannot deliver the next block in time " +
    `(${DEFAULT}/operate/alerts/scanners#scannerbehindhead): context deadline exceeded`;
  const page = await mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list"],
    params: { id: NET },
    adminForth: { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } },
    routes: {
      "GET /networks/status": {
        body: {
          checkpoints: [],
          history: [],
          lanes: [
            {
              blockchain_id: NET,
              task_name: `canonical-tron-live-${NET}`,
              status: "failed",
              last_error: error,
              last_failure_at: "2026-12-10T09:00:00Z",
            },
          ],
          read_modes: [{ blockchain_id: NET, credits_per_second: 5, reason: "rate_limited", check_requested_at: null }],
        },
      },
    },
  });
  const plan = page.findAll("a").find((link) => link.text().includes("reads on a small node plan"));
  assert.equal(plan?.attributes("href"), `${OWN}/operate/connect/tron#small-plans`);
  await button(page, "Details")!.trigger("click");
  assert.deepEqual(anchors(page, ".network-lanes code"), [opened(`${OWN}/operate/alerts/scanners#scannerbehindhead`)]);
});
