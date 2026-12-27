import { button, decide, drawn, mountPage, openDialog, posted, refusalShown, sent, settle } from "../standin/mount.js";
import { adminForthApi, core } from "../standin/spa.js";

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const NET = "b5b50000-0000-4000-8000-0000000000e1";
const network = { "/get_resource_data": { data: [{ id: NET, name: "tron", network: "nile", symbol: "TRX" }] } };
const status = {
  checkpoints: [
    {
      blockchain_id: NET,
      halted_at: "2026-12-01T10:00:00Z",
      halt_reason: "a reorg past the window",
      next_position: 812,
    },
  ],
  history: [],
  lanes: null,
  read_modes: [{ blockchain_id: NET, credits_per_second: 5, reason: "rate_limited", check_requested_at: null }],
};
const refusal = (code: string, message = code) => ({ status: 409, body: { error: { code, message } } });
const page = (keys: string[], routes = {}) =>
  mountPage("pages/NetworkDetail.vue", {
    keys: ["blockchains:list", ...keys],
    params: { id: NET },
    adminForth: network,
    routes: { "GET /networks/status": { body: status }, ...routes },
  });

test("Clear halt is offered on a halted network only with its key, and posts the reason to the network's clear-halt route", async () => {
  const without = await page([]);
  assert.ok(without.text().includes("Scanner halted"));
  assert.equal(drawn(without, "Clear halt"), false);

  const halted = await page(["custom:scanners.clear_halt"], {
    [`POST /networks/${NET}/clear-halt`]: refusal("network_not_halted"),
  });
  await decide(halted, "Clear halt", "the node has the block again");
  assert.deepEqual(posted(), [
    { route: `POST /networks/${NET}/clear-halt`, body: { reason: "the node has the block again" } },
  ]);
  assert.equal(refusalShown(), "Nothing changed: the network's scanner is not halted. Reload the page.");
});

test("Skip… is offered on a transaction the scanner cannot read only with its key and never on our own, and posts it to the network's skip-unreadable route", async () => {
  const block = "0000000004515fa0c7d1c2b3a4958677685940312233445566778899aabbccdd";
  const transaction = "9c78f385c7d1c2b3a4958677685940312233445566778899aabbccddeeff0011";
  const waiting = (ours: boolean | null, code = "transaction_is_ours") => ({
    "GET /networks/status": {
      body: {
        ...status,
        checkpoints: [{ blockchain_id: NET, halted_at: null, next_position: 72441760 }],
        unreadable: [
          { blockchain_id: NET, position: "72441760", block, transaction, ours },
          { blockchain_id: "b5b50000-0000-4000-8000-0000000000e2", position: "5", block, transaction, ours: false },
        ],
      },
    },
    [`POST /networks/${NET}/skip-unreadable`]: refusal(code),
  });
  const LINE = "Cannot read a transaction in block 72,441,760";
  const OURS = "One of your own addresses made this transaction, so it cannot be skipped";
  const without = await page(["custom:scanners.clear_halt"], waiting(false));
  assert.ok(without.text().includes(LINE));
  assert.equal(without.text().includes("in block 5"), false, "another network's");
  assert.equal(drawn(without, "Skip…"), false);

  const ours = await page(["*"], waiting(true));
  assert.ok(ours.text().includes(OURS));
  assert.equal(drawn(ours, "Skip…"), false);

  const unknown = await page(["*"], waiting(null));
  assert.ok(unknown.text().includes("The node does not show for sure who sent it, so look before you skip"));
  assert.equal(drawn(unknown, "Skip…"), true);

  const explorer = {
    data: [{ ...network["/get_resource_data"].data[0], explorer_url: "https://scan.test/tx/{{tx_id}}" }],
  };
  const words = {
    transaction_is_ours:
      "Nothing changed: one of your own addresses made this transaction, so skipping it could pay twice. Use another node, or wait for a release that reads it.",
    already_skipped: "Nothing changed: someone has already skipped this transaction. Reload the page.",
    not_waiting: "Nothing changed: the scanner no longer waits on this transaction. Reload the page.",
  };
  for (const [code, sentence] of Object.entries(words)) {
    const stopped = await mountPage("pages/NetworkDetail.vue", {
      keys: ["blockchains:list", "custom:scanners.skip_unreadable"],
      params: { id: NET },
      adminForth: { "/get_resource_data": explorer },
      routes: waiting(false, code),
    });
    await decide(stopped, "Skip…", "a stranger's contract call, seen on Tronscan", { confirm: "Skip" });
    assert.deepEqual(posted(), [], "nothing is sent without the tick");
    assert.ok(openDialog().text().includes("the money did not leave any of my addresses"));
    await openDialog().find('input[type="checkbox"]').setValue(true);
    await openDialog().find("form").trigger("submit");
    await settle();
    assert.equal(openDialog().find("dd a").attributes("href"), `https://scan.test/tx/${transaction}`);
    assert.ok(openDialog().text().includes("Try another node first."));
    assert.ok(openDialog().text().includes("72,441,760"));
    assert.deepEqual(posted(), [
      {
        route: `POST /networks/${NET}/skip-unreadable`,
        body: {
          block,
          transaction,
          nothing_left_own_addresses: true,
          reason: "a stranger's contract call, seen on Tronscan",
        },
      },
    ]);
    assert.equal(refusalShown(), sentence);
    await button(openDialog(), "Cancel")!.trigger("click");
    await settle();
    await button(stopped, "Skip…")!.trigger("click");
    await settle();
    assert.equal(openDialog().find<HTMLInputElement>('input[type="checkbox"]').element.checked, false, "asked anew");
    await button(openDialog(), "Cancel")!.trigger("click");
    await settle();
  }
});

test("Clear halt and Skip… show their result until the person closes the dialog, and only then the page drops the line", async () => {
  const reading = { ...status, checkpoints: [{ blockchain_id: NET, halted_at: null, next_position: 812 }] };
  const unreadable = [{ blockchain_id: NET, position: "812", block: "b1", transaction: "t1", ours: false }];
  for (const { door, path, result, before } of [
    { door: "Clear halt", path: "clear-halt", result: "Halt cleared", before: status },
    {
      door: "Skip…",
      path: "skip-unreadable",
      result: "Transaction skipped",
      before: { ...reading, unreadable },
    },
  ]) {
    const scanner: { body: unknown } = { body: before };
    const stopped = await page(["*"], { "GET /networks/status": scanner, [`POST /networks/${NET}/${path}`]: {} });
    const reads = () => sent.filter((request) => request.route === "GET /networks/status").length;
    const signal = async () => {
      const seen = reads();
      window.dispatchEvent(new Event("online"));
      await new Promise((later) => setTimeout(later, 300));
      await settle();
      assert.ok(reads() > seen, "premise: the page follows the scanner live");
    };

    // The scanner moves while the person still types the reason.
    await button(stopped, door)!.trigger("click");
    await settle();
    scanner.body = reading;
    await signal();
    assert.ok(openDialog().exists(), `${door}: a live update took the open dialog away`);

    await openDialog().findAll('input[type="text"]').at(-1)!.setValue("the node has the block again");
    const tick = openDialog().find('input[type="checkbox"]');
    if (tick.exists()) await tick.setValue(true);
    await openDialog().find("form").trigger("submit");
    await settle();
    await signal();
    assert.equal(openDialog().find('[role="status"]').text(), result);
    assert.ok(button(stopped, door) !== undefined, `${door}: the page dropped the line behind the open dialog`);

    await button(openDialog(), "Close")!.trigger("click");
    await settle();
    assert.equal(openDialog().exists(), false);
    assert.equal(drawn(stopped, door), false, `${door}: the page still shows what the door settled`);
    stopped.unmount();
  }
});

test("Check again is offered on a small node plan only with its key, and asks the network's check-plan route", async () => {
  const without = await page([]);
  assert.ok(without.text().includes("reads on a small node plan"));
  assert.equal(drawn(without, "Check again the node plan"), false);

  const plan = await page(["custom:blockchains.configure"], {
    [`POST /networks/${NET}/check-plan`]: refusal("plan_check_pending", "A check is already asked for."),
  });
  await button(plan, "Check again the node plan")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [{ route: `POST /networks/${NET}/check-plan`, body: {} }]);
  assert.equal(plan.find('[role="alert"]').text(), "A check is already asked for. (plan_check_pending)");
});

test("Start over is offered on a halted treasury binding only with the rebind key, and posts the typed name and reason", async () => {
  const binding = {
    network_id: NET,
    state: "halted",
    bound_address: "TBoundTreasury",
    derived_address: "TSeedTreasury",
    start_over: {
      reason: "seed_changed",
      network_name: "Tron Nile",
      customer_addresses: 3,
      payments: 2,
      payouts: 1,
      sweeps: 0,
      in_flight: 0,
      assets: [],
    },
  };
  const routes = {
    "GET /treasury-bindings": { body: { networks: [binding] } },
    [`POST /treasury-bindings/${NET}/start-over`]: refusal("rows_still_referenced"),
  };
  const START = "Start this network over with this seed…";
  const without = await page(["custom:balances.read"], routes);
  assert.ok(without.text().includes("Or ask a security administrator to start it over with this seed."));
  assert.equal(drawn(without, START), false);

  const halted = await page(["custom:balances.read", "custom:treasury.rebind"], routes);
  await button(halted, START)!.trigger("click");
  await settle();
  // The page says "tron Nile"; the dialog names the network once, as listNetworks does and the person types it.
  assert.equal(openDialog().attributes("aria-label"), "Start Tron Nile over with this seed?");
  await openDialog().findAll('input[type="text"]')[0].setValue("Tron Nile");
  await openDialog().findAll('input[type="text"]')[1].setValue("the seed was changed by mistake");
  await button(openDialog(), "Start over")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: `POST /treasury-bindings/${NET}/start-over`,
      body: { typed_name: "Tron Nile", reason: "the seed was changed by mistake" },
    },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing changed: another table still points at this network's rows. Remove what points at them, then try again.",
  );
});

test("Retry is offered on a failed treasury history only with its key and only where it can help, says why it failed, and posts to the wallet's resume-history route", async () => {
  const META = "b5b50000-0000-4000-8000-0000000000f1";
  const failed = (code: string) => ({
    "GET /networks/status": {
      body: {
        ...status,
        checkpoints: [],
        history: [
          {
            id: META,
            blockchain_id: NET,
            status: "failed",
            failure_code: code,
            failure_message: "Wallet history stopped: 403",
          },
        ],
      },
    },
    [`POST /wallets/${META}/resume-history`]: refusal("history_not_failed"),
  });
  const exhausted = failed("history_backfill_attempts_exhausted");
  const without = await page([], exhausted);
  assert.ok(without.text().includes("Treasury history failed"));
  assert.ok(without.text().includes("Wallet history stopped: 403"));
  assert.equal(drawn(without, "Retry"), false);
  assert.equal(drawn(await page(["*"], failed("history_main_wallet_uncertifiable")), "Retry"), false);

  const stopped = await page(["custom:lane_items.return"], exhausted);
  await decide(stopped, "Retry", "the key was wrong");
  assert.ok(openDialog().text().includes("history_backfill_attempts_exhausted"));
  assert.deepEqual(posted(), [
    { route: `POST /wallets/${META}/resume-history`, body: { reason: "the key was wrong" } },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing changed: this history has not failed, or someone has already retried it. Reload the page.",
  );
});

test("a treasury history that keeps trying says why beside its state, and nothing else on the page changes", async () => {
  const shown = async (retry_error: string | null) => {
    const history = [{ id: "m", blockchain_id: NET, status: "pending", last_index: 3, retry_error }];
    const open = await page([], { "GET /networks/status": { body: { ...status, history } } });
    await button(open, "Details")!.trigger("click");
    await button(open, "Technical")!.trigger("click");
    return open.text();
  };
  const why = ". Retrying: history backfill failed with code history_tron_provider_unavailable";
  const trying = await shown(why.slice(". Retrying: ".length));
  assert.match(
    trying,
    /Treasury history\s*Pending\. Retrying: history backfill failed with code history_tron_provider_unavailable/,
  );
  assert.equal(trying.replace(why, ""), await shown(null));
});

test("Raise… beside the deposit index is offered only with the rebind key, takes a higher whole number alone, and posts it to the network's deposit-index route", async () => {
  const routes = {
    "GET /networks/status": {
      body: { ...status, history: [{ id: "m", blockchain_id: NET, status: "completed", last_index: 41 }] },
    },
    [`POST /networks/${NET}/deposit-index`]: refusal(
      "index_not_above_the_counter",
      "there is nothing to raise: the next address is already above 57",
    ),
  };
  const without = await page(["custom:lane_items.return"], routes);
  await button(without, "Details")!.trigger("click");
  assert.match(without.text(), /Deposit index\s*41/);
  assert.equal(drawn(without, "Raise…"), false);

  const open = await page(["custom:treasury.rebind"], routes);
  await button(open, "Details")!.trigger("click");
  await decide(open, "Raise…", "the old api's log", { confirm: "Raise" });
  assert.ok(openDialog().text().includes("on every network of the same seed. It cannot be lowered again."));
  for (const typed of ["", "41", "1e5", "-60", "50.5"]) {
    await openDialog().findAll('input[type="text"]')[0].setValue(typed);
    assert.equal(button(openDialog(), "Raise")!.attributes("disabled") !== undefined, true, `"${typed}" is no index`);
  }
  assert.deepEqual(posted(), []);
  await openDialog().findAll('input[type="text"]')[0].setValue("50");
  await openDialog().find("form").trigger("submit");
  await settle();
  assert.deepEqual(posted(), [
    { route: `POST /networks/${NET}/deposit-index`, body: { index: 50, reason: "the old api's log" } },
  ]);
  // Another person may have raised it meanwhile: the backend's words name the index.
  assert.match(refusalShown(), /nothing to raise: the next address is already above 57/);
});

test("The deposit and payout switches are drawn for an enabled token only with the configure key, and post the switch", async () => {
  const assets = {
    [`GET /networks/${NET}/assets`]: {
      body: {
        data: [
          {
            id: "b5b50000-0000-4000-8000-0000000000a1",
            symbol: "TRX",
            standard: "native",
            state: "active",
            deposit: true,
            withdraw: true,
          },
          {
            id: "b5b50000-0000-4000-8000-0000000000a2",
            symbol: "USDT",
            standard: "trc20",
            state: "active",
            deposit: true,
            withdraw: false,
          },
        ],
      },
    },
  };
  const panel = (keys: string[], routes = {}) =>
    mountPage("components/AssetsPanel.vue", {
      keys,
      props: { networkId: NET, adminUser: { permissions: keys }, sweep: null },
      routes: { ...assets, ...routes },
    });
  const without = await panel([]);
  assert.equal(without.findAll('[role="switch"]').length, 0);

  const capability = "POST /assets/b5b50000-0000-4000-8000-0000000000a2/capability";
  const switches = await panel(["custom:blockchains.configure"], { [capability]: refusal("capability_unchanged") });
  assert.deepEqual(
    switches
      .findAll('[role="switch"]')
      .map((found) => [found.attributes("aria-label"), found.attributes("aria-checked")]),
    [
      ["USDT deposits", "true"],
      ["USDT payouts", "false"],
    ],
    "the network's own coin has no switch",
  );
  await decide(switches, "USDT deposits", "the token is being delisted", { confirm: "Turn off" });
  assert.equal(refusalShown(), "Nothing changed: it was already so. Reload the page.");
  await button(openDialog(), "Cancel")!.trigger("click");
  await decide(switches, "USDT payouts", "the issuer is back", { confirm: "Turn on" });
  assert.deepEqual(posted(), [
    { route: capability, body: { capability: "deposit", enabled: false, reason: "the token is being delisted" } },
    { route: capability, body: { capability: "payout", enabled: true, reason: "the issuer is back" } },
  ]);
});

test("Enabling a second active asset of one coin asks for a tick beside it, then posts the confirmation", async () => {
  const token = "b5b50000-0000-4000-8000-0000000000a3";
  const enable = `POST /networks/${NET}/assets/${token}/enable`;
  const panel = await mountPage("components/AssetsPanel.vue", {
    keys: ["custom:blockchains.configure"],
    props: { networkId: NET, adminUser: { permissions: ["custom:blockchains.configure"] }, sweep: null },
    routes: {
      [`GET /networks/${NET}/assets`]: {
        body: { data: [{ id: token, symbol: "USDT", standard: "trc20", state: "pending_validation" }] },
      },
      [enable]: refusal("coin_already_active", "another asset of this coin is active on the network"),
    },
  });
  const submit = async () => {
    await panel.find("form").trigger("submit");
    await settle();
  };
  await button(panel, /^Enable/)!.trigger("click");
  await settle();
  const fields = panel.findAll('form input[type="text"]');
  await fields[0].setValue("tronscan");
  await fields[1].setValue("a second USDT contract");
  assert.equal(panel.findAll('form input[type="checkbox"]').length, 2, "no tick before the door asks");
  await submit();
  const ticks = panel.findAll('form input[type="checkbox"]');
  assert.equal(ticks.length, 3);
  assert.ok(panel.find("form").text().includes("Beside the active USDT"));
  await ticks[2].setValue(true);
  await submit();
  const body = { deposit: true, withdraw: false, verification_source: "tronscan", reason: "a second USDT contract" };
  assert.deepEqual(posted(), [
    { route: enable, body },
    { route: enable, body: { ...body, confirm_same_coin: true } },
  ]);
});

test("Count posts the reading it showed with the amount typed back, and only once that amount matches", async () => {
  const asset = {
    asset_id: "b5b50000-0000-4000-8000-0000000000a1",
    symbol: "TRX",
    decimals: 6,
    gap: "61.889039",
    gap_state: "countable",
    counted: "1000",
    custody: {
      amount: "1061.889039",
      treasury: "1061.889039",
      deposits: "0",
      deposits_complete: true,
      position: 812,
      block_hash: null,
      read_at: "2026-12-01T10:00:00Z",
      source: "node",
    },
  };
  const refused = { status: 409, body: { error: { code: "negative_gap", message: "x" } } };
  const dialog = await mountPage("components/TreasuryCount.vue", {
    keys: [],
    props: { networkId: NET },
    routes: { "POST /treasury/counts": refused },
  });
  await (dialog.vm as unknown as { open(asset: unknown): Promise<void> }).open(asset);
  await settle();
  const [reason, typed] = openDialog().findAll('input[type="text"]');
  await reason.setValue("the faucet top-up");
  await typed.setValue("61.88904");
  assert.equal(
    button(openDialog(), "Count")!.attributes("disabled"),
    "",
    "Count is offered for an amount that was not typed back",
  );
  await typed.setValue("61.889039");
  await button(openDialog(), "Count")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [
    {
      route: "POST /treasury/counts",
      body: {
        network_id: NET,
        chain_asset_id: asset.asset_id,
        position: 812,
        expected_gap: "61.889039",
        reason: "the faucet top-up",
        typed_amount: "61.889039",
      },
    },
  ]);
  assert.equal(
    refusalShown(),
    "Nothing was counted: the ledger counts more than the treasury holds. That is an alarm, not a count.",
  );
});

test("Auto sweep is switched only with the run key, and posts the switch with its reason", async () => {
  const state = {
    network_id: NET,
    lane_enabled: true,
    lane_reason: null,
    auto_sweep: true,
    payouts_need_auto_sweep: false,
    interval_minutes: null,
    opens_now: true,
    last_sweep_at: null,
    assets: [],
  };
  const autoSweep = (keys: string[], routes = {}) =>
    mountPage("components/AutoSweep.vue", {
      keys,
      props: { networkId: NET, adminUser: { permissions: keys }, state },
      routes,
    });
  assert.equal(drawn(await autoSweep(["blockchains:show"]), "Auto sweep"), false);

  const route = `POST /sweeps/networks/${NET}`;
  const page = await autoSweep(["blockchains:show", "custom:sweeps.run"], {
    [route]: refusal("sweep_lane_busy", "A sweep pass is running. Try again when it ends."),
  });
  await decide(page, "Auto sweep", "deposits stay put during the audit", { confirm: "Turn off" });
  assert.deepEqual(posted(), [{ route, body: { enabled: false, reason: "deposits stay put during the audit" } }]);
  assert.equal(refusalShown(), "A sweep pass is running. Try again when it ends.");
});

test("Change confirmations is offered only with its key, warns before it lowers the bar, and posts the count and reason", async () => {
  const change = (keys: string[], routes = {}) =>
    mountPage("components/ConfirmationRule.vue", {
      keys,
      props: {
        networkId: NET,
        rule: { version: 3, required_confirmation_count: 20 },
        adminUser: { permissions: keys },
      },
      routes,
    });
  assert.equal(drawn(await change(["confirmation_policy_heads:show"]), "Change"), false);

  const route = `POST /networks/${NET}/confirmation-policy`;
  const page = await change(["custom:confirmation_policy.configure"], {
    [route]: refusal("policy_changed", "Another version was activated meanwhile."),
  });
  await button(page, "Change")!.trigger("click");
  await settle();
  const [count, reason] = openDialog().findAll("input");
  // The door refuses a reason over 200 characters; the field stops there.
  assert.equal(reason.attributes("maxlength"), "200");
  await count.setValue("12");
  await reason.setValue("the chain finalizes faster since its upgrade");
  await button(openDialog(), "Activate version 4")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [
    { route, body: { required_confirmation_count: 12, change_reason: "the chain finalizes faster since its upgrade" } },
  ]);
  assert.deepEqual(
    openDialog()
      .findAll('[role="alert"]')
      .map((found) => found.text()),
    [
      "Lowering the bar credits deposits on less finality. A reorg can still take back money released under the lower rule.",
      "Another version was activated meanwhile. (policy_changed)",
    ],
  );
  assert.equal(page.emitted("changed"), undefined, "a refused change was announced");
});

test("A network's page shows its confirmations with who set them and why, and reads both again after a change", async () => {
  let current = { version: 3, count: 20, by: "ops@example.invalid", reason: "the first policy" };
  const head = () => ({
    policy_id: "b5b50000-0000-4000-8000-0000000000f1",
    policy_version: current.version,
    created_by: current.by,
    activated_at: "2026-12-01T10:00:00Z",
    change_reason: current.reason,
  });
  const catalog = () => ({
    body: {
      assets: [],
      networks: [{ id: NET, confirmation: { version: current.version, required_confirmation_count: current.count } }],
    },
  });
  const routes: Record<string, unknown> = {
    "GET /catalog": catalog(),
    [`POST /networks/${NET}/confirmation-policy`]: { body: { version: 4 } },
  };
  const open = async (keys: string[]) => {
    const page = await mountPage("pages/NetworkDetail.vue", {
      keys: ["custom:reference.read", ...keys],
      params: { id: NET },
      adminForth: ({ body }) =>
        body.resourceId === "confirmation_policy_heads" ? { data: [head()] } : network["/get_resource_data"],
      routes: routes as never,
    });
    await button(page, "Details")!.trigger("click");
    await button(page, "Technical")!.trigger("click");
    return page;
  };
  const row = (page: Awaited<ReturnType<typeof open>>, label: string) =>
    page.findAll("dl > div").find((found) => found.find("dt").text() === label);
  const headReads = () => adminForthApi.calls.filter(({ body }) => body.resourceId === "confirmation_policy_heads");

  const without = await open([]);
  assert.equal(row(without, "Confirmations")!.find("dd").text(), "20");
  assert.equal(row(without, "Activated by"), undefined);
  assert.equal(headReads().length, 0, "the history is read without its key");

  const page = await open(["confirmation_policy_heads:show", "custom:confirmation_policy.configure"]);
  assert.deepEqual(headReads()[0].body.filters, [{ field: "blockchain_id", operator: "eq", value: NET }]);
  const history = () => ["Version", "Activated by", "Reason"].map((label) => row(page, label)!.find("dd").text());
  assert.deepEqual(history(), ["3", "ops@example.invalid", "the first policy"]);
  assert.equal(row(page, "Policy ID")!.find("dd").text(), head().policy_id);
  assert.notEqual(row(page, "Activated at")!.find("dd").text(), "—");

  await button(page, "Change")!.trigger("click");
  await settle();
  const [count, reason] = openDialog().findAll("input");
  await count.setValue("30");
  await reason.setValue("deeper reorgs seen");
  assert.equal(openDialog().find('[role="alert"]').exists(), false, "raising the bar warned");
  current = { version: 4, count: 30, by: "admin@example.invalid", reason: "deeper reorgs seen" };
  routes["GET /catalog"] = catalog();
  await button(openDialog(), "Activate version 4")!.trigger("click");
  await settle();
  assert.equal(openDialog().exists(), false, "the dialog stayed open");
  assert.ok(row(page, "Confirmations")!.find("dd").text().startsWith("30"));
  assert.equal(row(page, "Confirmations")!.find('[role="status"]').text(), "Version 4 activated.");
  assert.deepEqual(history(), ["4", "admin@example.invalid", "deeper reorgs seen"]);

  await button(page, "Change")!.trigger("click");
  await settle();
  assert.equal(row(page, "Confirmations")!.find('[role="status"]').text(), "", "the last change's notice stayed");
});

test("A network with no rule says its deposits cannot be credited; one whose rule was not read does not", async () => {
  const open = async (catalog: unknown) => {
    const found = await page(["custom:reference.read", "custom:confirmation_policy.configure"], {
      "GET /catalog": catalog,
    });
    await button(found, "Details")!.trigger("click");
    return found;
  };
  const NO_RULE = "No rule: deposits on this network cannot be credited.";
  const none = await open({ body: { assets: [], networks: [{ id: NET, confirmation: null }] } });
  assert.ok(none.text().includes(NO_RULE));
  assert.equal(drawn(none, "Change"), false);
  assert.equal((await open({ status: 500 })).text().includes(NO_RULE), false);
});

test("an EVM network with no fee limits says on its page that it only receives", async () => {
  const open = async (policy: unknown) => {
    const page = await mountPage("pages/NetworkDetail.vue", {
      keys: ["blockchains:list", "blockchains:show", "custom:reference.read"],
      params: { id: NET },
      adminForth: { "/get_resource_data": { data: [{ id: NET, name: "Base", network: "EVM", symbol: "ETH" }] } },
      routes: {
        "GET /networks/status": { body: { checkpoints: [], history: [], lanes: null } },
        [`GET /networks/${NET}/fee-policy`]: { body: { policy } },
      },
    });
    await button(page, "Details")!.trigger("click");
    return page.text();
  };
  const ONLY_RECEIVES = "Not set: this network only receives";
  assert.ok((await open(null)).includes(ONLY_RECEIVES));
  const limits = {
    maximum_gas_limit: "200000",
    maximum_fee_per_gas_atomic: "50000000000",
    maximum_total_fee_atomic: "5000000000000000",
  };
  const set = await open(limits);
  assert.ok(set.includes("200,000 gas · 50 gwei · 0.005 ETH"));
  assert.equal(set.includes(ONLY_RECEIVES), false);
});

test("Fee limits holds its reason to the 200 characters the door takes", async () => {
  const limits = await mountPage("components/FeeLimits.vue", {
    keys: [],
    props: { networkId: NET, symbol: "ETH", policy: null, adminUser: { permissions: ["custom:fee_policy.configure"] } },
  });
  await button(limits, "Change")!.trigger("click");
  await settle();
  assert.equal(openDialog().findAll('input[type="text"]').at(-1)!.attributes("maxlength"), "200");
});

test("Fee limits starts from the newest estimation and sends a changed percent in basis points", async () => {
  const policy = {
    revision: "3",
    maximum_gas_limit: "200000",
    maximum_fee_per_gas_atomic: "50000000000",
    maximum_total_fee_atomic: "5000000000000000",
    gas_headroom_bps: 12000,
    base_fee_headroom_bps: 20000,
    slow_fee_multiplier_bps: 10000,
    normal_fee_multiplier_bps: 12000,
    fast_fee_multiplier_bps: 15000,
    created_at: "2026-11-25T00:00:00Z",
  };
  const route = `POST /networks/${NET}/fee-policy`;
  const limits = await mountPage("components/FeeLimits.vue", {
    keys: [],
    props: { networkId: NET, symbol: "ETH", policy, adminUser: { permissions: ["custom:fee_policy.configure"] } },
    routes: { [route]: { body: { revision: 4 } } },
  });
  await button(limits, "Change")!.trigger("click");
  await settle();
  const fields = openDialog().findAll('input[type="text"]');
  assert.deepEqual(
    fields.map((field) => (field.element as HTMLInputElement).value),
    ["200000", "50", "0.005", "120", "200", "100", "120", "150", ""],
  );
  await fields[4].setValue("250");
  await fields.at(-1)!.setValue("base fees jump on this chain");
  await button(openDialog(), "Save")!.trigger("click");
  await settle();
  assert.deepEqual(posted(), [
    {
      route,
      body: {
        maximum_gas_limit: 200000,
        maximum_fee_per_gas_atomic: "50000000000",
        maximum_total_fee_atomic: "5000000000000000",
        gas_headroom_bps: 12000,
        base_fee_headroom_bps: 25000,
        slow_fee_multiplier_bps: 10000,
        normal_fee_multiplier_bps: 12000,
        fast_fee_multiplier_bps: 15000,
        change_reason: "base fees jump on this chain",
      },
    },
  ]);
});

test("Networks adds a token for its key's holder, and links how the install's settings add an EVM network", async (t) => {
  t.after(() => (core.config = null));
  core.config = { loginPageInjections: { panelHeader: [{ meta: { mode: "testnet", docs: "https://docs.example" } }] } };
  const open = (keys: string[]) =>
    mountPage("pages/Blockchains.vue", {
      keys,
      adminForth: network,
      routes: { "GET /networks/status": { body: status } },
    });
  const link = (found: Awaited<ReturnType<typeof open>>) =>
    found
      .findAll("a")
      .find((anchor) => anchor.text() === "Add an EVM network")
      ?.attributes("href");

  const viewer = await open([]);
  assert.equal(drawn(viewer, /^Add/), false);
  assert.equal(link(viewer), "https://docs.example/operate/connect/evm-nodes#add-a-network");
  const page = readFileSync(new URL("../../../docs-site/operate/connect/evm-nodes.md", import.meta.url), "utf8");
  assert.match(page, /^##+ .* \{#add-a-network\}$/m);
  viewer.unmount();

  const holder = await open(["custom:blockchains.configure"]);
  await button(holder, "Add token")!.trigger("click");
  await settle();
  assert.ok(button(openDialog(), "Look up"), "Add token did not open its dialog");
});
