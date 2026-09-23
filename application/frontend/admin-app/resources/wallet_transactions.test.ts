import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction } from "adminforth";
import transactions from "./wallet_transactions.js";
import { TOPIC_KEYS, type LiveTopic } from "../custom/liveTopics.js";

const NETWORKS = [{ id: "btc-signet", chain_id: "bitcoin", name: "Bitcoin", network: "SIGNET", explorer_url: "https://mempool.space/signet/tx/{{tx_id}}" }];
const FAMILIES = [{ id: "bitcoin", code: "bitcoin", logo_url: "/static/btc.svg" }];

function adminforthWith(wallets: () => Promise<unknown[]>) {
  return {
    resource: (name: string) => ({
      list: async () => (name === "blockchains" ? NETWORKS : name === "chains" ? FAMILIES : wallets()),
    }),
  };
}

const run = (hook: unknown, rows: Record<string, unknown>[], adminforth: unknown) =>
  (hook as AfterDataSourceResponseFunction)({ response: rows, adminforth } as unknown as Parameters<AfterDataSourceResponseFunction>[0]);

test("the detail page gets the network annotations even when the viewer holds no address field", async () => {
  const resource = transactions("testnet");
  // Withheld address columns are stripped before this hook runs, so there is nothing to probe.
  const rows: Record<string, unknown>[] = [{ id: "m1", blockchain_id: { pk: "btc-signet", label: "Bitcoin (SIGNET)" }, tx_hash: "ab12" }];
  const result = await run(resource.hooks?.show?.afterDatasourceResponse, rows, adminforthWith(async () => {
    throw new Error("no address was probed, so wallets must not be read");
  }));
  assert.equal(result.ok, true);
  assert.equal(rows[0]._chain_code, "bitcoin");
  assert.equal(rows[0]._chain_name, "Bitcoin");
  assert.equal(rows[0]._chain_logo_url, "/static/btc.svg");
  assert.match(String(rows[0]._explorer_tx_url), /signet\/tx\/ab12$/);
});

test("a failed network lookup still resolves ownership, and a failed ownership lookup still names the network", async () => {
  const resource = transactions("testnet");
  const hook = resource.hooks?.list?.afterDatasourceResponse;
  const owned: Record<string, unknown>[] = [{ id: "m1", blockchain_id: "btc-signet", sender_address: "tb1qours" }];
  await run(hook, owned, {
    resource: (name: string) => ({
      list: async () => {
        if (name === "wallets") return [{ id: "w1", address: "tb1qours" }];
        throw new Error("catalog down");
      },
    }),
  });
  assert.equal(owned[0]._sender_wallet_id, "w1");

  const named: Record<string, unknown>[] = [{ id: "m2", blockchain_id: "btc-signet", sender_address: "tb1qother" }];
  await run(hook, named, adminforthWith(async () => {
    throw new Error("wallets down");
  }));
  assert.equal(named[0]._chain_name, "Bitcoin");
  assert.equal(named[0]._addresses_unresolved, true);
});

test("the list shows Time, Network, Amount, Counterparty and Status, and the hash only on the detail", () => {
  const resource = transactions("testnet");
  const listed = resource.columns
    .filter((column) => (column.showIn as { list?: unknown } | undefined)?.list !== false)
    .map((column) => column.label);
  assert.deepEqual(listed, ["Time", "Network", "Amount", "Counterparty", "Status"]);
  const state = resource.columns.find((column) => column.name === "state")!;
  assert.deepEqual(state.enum?.map((entry) => entry.label), ["Pending", "Confirming", "Confirmed", "Reverted"]);
});

test("the list reloads in place on a topic its own viewers may subscribe to", () => {
  const injection = transactions("testnet").options?.pageInjections?.list?.afterBreadcrumbs as { file: string; meta: { topics: LiveTopic[] } };
  assert.equal(injection.file, "@@/LiveList.vue");
  assert.deepEqual(injection.meta.topics, ["transactions"]);
  // A topic this list's own key cannot open is refused at subscribe, and the list stays silently static.
  for (const topic of injection.meta.topics) assert.ok(TOPIC_KEYS[topic].includes("wallet_transactions:list"), topic);
});
