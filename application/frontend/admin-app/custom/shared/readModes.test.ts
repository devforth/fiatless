import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { PLAN_MODES_DOC, readModeLine, readModesOf } from "./readModes.js";
import { attentionLines } from "./homeBalances.js";

const NETWORK = "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11";
const MODE = {
  blockchain_id: NETWORK,
  network_name: "Tron",
  network: "nile",
  credits_per_second: 500,
  reason: "per_second_limit",
  check_requested_at: null,
};

test("a network on a small node plan reads as one plain warning that links the docs", () => {
  assert.deepEqual(readModeLine(MODE), {
    key: `read-mode:${NETWORK}`,
    what: "Tron Nile reads on a small node plan",
    short: "500 credits/s",
    detail: "TRX a contract sends is not credited by itself. Deposits show up to a minute later.",
    href: PLAN_MODES_DOC,
    asked: false,
  });
  assert.equal(readModeLine({ ...MODE, reason: "daily_credits" }, "Tron Nile").short, "Day's credits spent");
  assert.equal(readModeLine({ ...MODE, check_requested_at: "2026-12-08T03:00:00Z" }).asked, true);
  assert.deepEqual(readModesOf([MODE, { blockchain_id: NETWORK }, null, "x"]), [MODE]);
  assert.deepEqual(readModesOf(undefined), []);
});

// The link opens the Tron Connect page's section on the two modes, where docs.yml publishes the site (clean URLs).
test("the warning's link opens the docs section on small plans", () => {
  const match = /^https:\/\/devforth\.github\.io\/fiatless\/([a-z/-]+)#([a-z-]+)$/.exec(PLAN_MODES_DOC);
  assert.ok(match, PLAN_MODES_DOC);
  const page = readFileSync(new URL(`../../../docs-site/${match[1]}.md`, import.meta.url), "utf8");
  assert.match(page, new RegExp(`^## .+ \\{#${match[2]}\\}$`, "m"), `no ${match[1]}.md heading has the id ${match[2]}`);
  const workflow = readFileSync(new URL("../../../../../.github/workflows/docs.yml", import.meta.url), "utf8");
  assert.match(
    workflow,
    /DOCS_SITE_URL: https:\/\/devforth\.github\.io\/fiatless\//,
    "docs.yml publishes the site elsewhere",
  );
});

test("Home's needs attention puts each small plan first, linking the docs", () => {
  const lines = attentionLines({
    shortfalls: [],
    canTopUp: false,
    payouts: [{ id: "p", status: "failed", chain_asset_id: "a", amount: "1", symbol: "TRX" } as never],
    coinOf: () => undefined,
    symbolOf: () => "TRX",
    payoutHref: () => "",
    payoutsHref: "",
    readModes: [MODE],
  });
  assert.equal(lines.length, 2);
  assert.deepEqual(
    [lines[0].key, lines[0].what, lines[0].href, lines[0].tone],
    [`read-mode:${NETWORK}`, "Tron Nile reads on a small node plan", PLAN_MODES_DOC, "warn"],
  );
  assert.equal(
    attentionLines({
      shortfalls: [],
      canTopUp: false,
      payouts: [],
      coinOf: () => undefined,
      symbolOf: () => "",
      payoutHref: () => "",
      payoutsHref: "",
    }).length,
    0,
  );
});
