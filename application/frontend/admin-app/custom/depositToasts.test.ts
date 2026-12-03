import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { baseline, dialogOpen, nextToasts, type Arrival } from "./depositToasts.js";

const arrival = (stage: Arrival["stage"], extra: Partial<Arrival> = {}): Arrival => ({
  id: "tx1", asset_id: "btc", chain_name: "Bitcoin", network: "SIGNET", symbol: "BTC", amount: "0.01", stage, ...extra,
});

test("a top-up says seen once in a block, then credited where it counts by itself, else confirmed and needs Count", () => {
  let seen = baseline([]);
  let step = nextToasts(seen, [arrival("seen")]);
  assert.deepEqual(step.toasts, [{ variant: "info", message: "Deposit seen: +0.01 BTC on Bitcoin Signet" }]);
  seen = step.seen;
  step = nextToasts(seen, [arrival("credited")]);
  assert.deepEqual(step.toasts, [{ variant: "success", message: "Deposit credited: +0.01 BTC" }]);
  assert.deepEqual(nextToasts(baseline([arrival("seen")]), [arrival("needs_count")]).toasts,
    [{ variant: "warning", message: "Deposit confirmed: +0.01 BTC, needs Count" }]);
  assert.deepEqual(nextToasts(baseline([arrival("seen")]), [arrival("confirmed")]).toasts,
    [{ variant: "success", message: "Deposit confirmed: +0.01 BTC" }], "an unknown counting is never called credited");
});

test("a reload repeats nothing: what the first read found is the baseline", () => {
  const first = baseline([arrival("seen"), arrival("credited", { id: "tx2" })]);
  assert.deepEqual(nextToasts(first, [arrival("seen"), arrival("credited", { id: "tx2" })]).toasts, []);
});

test("a repeated signal says nothing, and a top-up confirmed while the tab was away says its last stage once", () => {
  const seen = nextToasts(baseline([]), [arrival("seen")]).seen;
  assert.deepEqual(nextToasts(seen, [arrival("seen")]).toasts, []);
  // A hidden tab or a dropped socket reads again on return: the stage it missed, once.
  const missed = nextToasts(baseline([]), [arrival("credited")]);
  assert.deepEqual(missed.toasts.map((toast) => toast.message), ["Deposit credited: +0.01 BTC"]);
  assert.deepEqual(nextToasts(missed.seen, [arrival("credited")]).toasts, []);
});

test("past seen a top-up says one stage: its network starting or stopping to count by itself later says nothing", () => {
  const counted = nextToasts(baseline([arrival("seen")]), [arrival("needs_count")]);
  assert.equal(counted.toasts.length, 1);
  assert.deepEqual(nextToasts(counted.seen, [arrival("credited")]).toasts, []);
  assert.deepEqual(nextToasts(baseline([arrival("credited")]), [arrival("needs_count")]).toasts, []);
});

test("a seen top-up that leaves the chain is never called credited, and is forgotten", () => {
  const seen = nextToasts(baseline([]), [arrival("seen")]).seen;
  const gone = nextToasts(seen, []);
  assert.deepEqual(gone.toasts, []);
  assert.equal(gone.seen.size, 0);
});

// AdminForth keeps every Dialog's panel in the page, hidden, so one sits on every screen: only a shown one holds toasts.
test("an open dialog holds the toasts and a closed one does not", () => {
  const page = (...shown: boolean[]) => ({
    querySelectorAll: (selector: string) => {
      assert.equal(selector, '[role="dialog"], dialog[open], [aria-modal="true"]');
      return shown.map((visible) => ({ checkVisibility: () => visible })) as unknown as NodeListOf<Element>;
    },
  });
  assert.equal(dialogOpen(page()), false);
  assert.equal(dialogOpen(page(false, false, false)), false, "the Networks page's closed Add dialogs held every toast");
  assert.equal(dialogOpen(page(false, true)), true);
});

test("the toasts read needs balances.read, waits for an open dialog, and carries no address", () => {
  const header = readFileSync(new URL("./ConsoleHeader.vue", import.meta.url), "utf8");
  assert.match(header, /<DepositToasts v-if="mayReadBalances" \/>/);
  assert.match(header, /const mayReadBalances = computed\(\(\) => can\(core\.adminUser, "custom:balances\.read"\)\);/);
  const toasts = readFileSync(new URL("./DepositToasts.vue", import.meta.url), "utf8");
  assert.match(toasts, /consoleReply\("GET", "\/receive\/arrivals"\)/);
  // Every tab of every page runs it, and it costs a second and a half at airdrop scale: one read per 10 s at most.
  assert.match(toasts, /<LiveUpdates :topics="\['balances', 'transactions'\]" @change="changed" \/>/);
  assert.match(toasts, /setTimeout\(\(\) => \{ timer = null; last = Date\.now\(\); void read\(\); \}, badgeRefreshDelay\(last, Date\.now\(\), 10_000\)\)/);
  assert.match(toasts, /if \(dialogOpen\(document\)\) \{\s*waiting = setTimeout\(flush, 1000\);/);
  assert.doesNotMatch(readFileSync(new URL("./depositToasts.ts", import.meta.url), "utf8"), /address|tx_hash/);
});
