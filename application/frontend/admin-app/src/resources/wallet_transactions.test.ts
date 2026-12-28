import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction } from "adminforth";
import transactions, { HELD_PAYMENT_SENDS_TO_SQL, annotateOwnWallet } from "./wallet_transactions.js";
import { HELD_PAYMENT_ANNOTATION, OWN_WALLET_ANNOTATION } from "../../custom/shared/addressDisplay.js";
import { TOPIC_KEYS } from "../../custom/shared/liveTopics.js";

const NETWORKS = [
  {
    id: "btc-signet",
    chain_id: "bitcoin",
    name: "Bitcoin",
    network: "SIGNET",
    explorer_url: "https://mempool.space/signet/tx/{{tx_id}}",
  },
];
const FAMILIES = [{ id: "bitcoin", code: "bitcoin", logo_url: "/static/btc.svg" }];

function adminforthWith(wallets: () => Promise<unknown[]>) {
  return {
    resource: (name: string) => ({
      list: async () => (name === "blockchains" ? NETWORKS : name === "chains" ? FAMILIES : wallets()),
    }),
  };
}

// A phase's hooks in order, as AdminForth runs a list of them; the first refusal stops it.
const run = async (
  hooks: unknown,
  rows: Record<string, unknown>[],
  adminforth: unknown,
  adminUser: unknown = { permissions: [] },
) => {
  for (const hook of ([] as unknown[]).concat(hooks)) {
    const result = await (hook as AfterDataSourceResponseFunction)({
      response: rows,
      adminforth,
      adminUser,
    } as unknown as Parameters<AfterDataSourceResponseFunction>[0]);
    if (!result.ok) return result;
  }
  return { ok: true };
};

test("the detail page gets the network annotations even when the viewer holds no address field", async () => {
  const resource = transactions("testnet");
  // Withheld address columns are stripped before this hook runs, so there is nothing to probe.
  const rows: Record<string, unknown>[] = [
    { id: "m1", blockchain_id: { pk: "btc-signet", label: "Bitcoin (SIGNET)" }, tx_hash: "ab12" },
  ];
  const result = await run(
    resource.hooks?.show?.afterDatasourceResponse,
    rows,
    adminforthWith(async () => {
      throw new Error("no address was probed, so wallets must not be read");
    }),
  );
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
  await run(
    hook,
    named,
    adminforthWith(async () => {
      throw new Error("wallets down");
    }),
  );
  assert.equal(named[0]._chain_name, "Bitcoin");
  assert.equal(named[0]._addresses_unresolved, true);
});

test("the list and the page mark what took a held payment to its address and name that address, not the token's contract", async () => {
  const rows = () =>
    [
      { id: "m1", chain_transaction_id: { pk: "t1", label: "t1" }, recipient_address: "TContract" },
      { id: "m2", chain_transaction_id: "t2", recipient_address: "TOther" },
      { id: "m3", chain_transaction_id: "t3", recipient_address: "tb1qshop" },
      { id: "m4", chain_transaction_id: "t4", recipient_address: null },
      // The viewer may not read a recipient.
      { id: "m5", chain_transaction_id: "t1" },
    ] as Record<string, unknown>[];
  const withSends = (query: () => Promise<{ rows: { id: string; address: string | null }[] }>) => ({
    resource: () => ({ list: async () => [], dataConnector: { client: { query } } }),
  });
  for (const phase of ["list", "show"] as const) {
    const hook = transactions("testnet").hooks?.[phase]?.afterDatasourceResponse;
    const marked = rows();
    await run(
      hook,
      marked,
      withSends(async () => ({
        rows: [
          { id: "t1", address: "TShop" },
          { id: "t3", address: null },
          { id: "t4", address: "SoShop" },
        ],
      })),
    );
    assert.deepEqual(
      marked.map((row) => [row[HELD_PAYMENT_ANNOTATION], row.recipient_address]),
      [
        [true, "TShop"],
        [false, "TOther"],
        [true, "tb1qshop"],
        [true, "SoShop"],
        [true, undefined],
      ],
    );
    const unread = rows();
    const result = await run(
      hook,
      unread,
      withSends(async () => {
        throw new Error("database down");
      }),
    );
    assert.equal(result.ok, true);
    assert.ok(unread.every((row) => row[HELD_PAYMENT_ANNOTATION] !== true));
    assert.equal(unread[0].recipient_address, "TContract");
  }
});

test("a search by address finds a held payment's send too, whose transaction names the token's contract", async () => {
  const [, search] = [transactions("testnet").hooks?.list?.beforeDatasourceRequest].flat();
  const asked = (fields: string[]) => [
    { field: "state", operator: "eq", value: "confirmed" },
    { operator: "or", subFilters: fields.map((field) => ({ field, operator: "ilike", value: "TShop" })) },
  ];
  const ask = async (filters: unknown[], query: (sql: string, values: unknown[]) => Promise<unknown>) => {
    const adminforth = { resource: () => ({ dataConnector: { client: { query } } }) };
    return search!({ query: { filters }, adminforth } as unknown as Parameters<NonNullable<typeof search>>[0]);
  };
  const sends = async (sql: string, values: unknown[]) => {
    assert.deepEqual([sql, values], [HELD_PAYMENT_SENDS_TO_SQL, ["TShop"]]);
    return { rows: [{ id: "t1" }, { id: "t4" }] };
  };
  const found = asked(["tx_hash", "recipient_address"]);
  assert.deepEqual(await ask(found, sends), { ok: true });
  assert.deepEqual(found[1].subFilters?.slice(2), [
    { field: "chain_transaction_id", operator: "in", value: ["t1", "t4"] },
  ]);
  const none = asked(["tx_hash", "recipient_address"]);
  await ask(none, async () => ({ rows: [] }));
  assert.equal(none[1].subFilters?.length, 2, "no empty IN");
  // The viewer may not read a recipient.
  const withheld = asked(["tx_hash"]);
  let read = false;
  const answered = await ask(withheld, async () => {
    read = true;
    return { rows: [] };
  });
  assert.deepEqual([answered, read], [{ ok: true }, false], "a session that may not read a recipient asks for none");
  const down = async () => {
    throw new Error("database down");
  };
  assert.equal((await ask(asked(["recipient_address"]), down)).ok, false, "a search that cannot look says so");
});

test("a movement's own wallet address reaches its page only for a session that may read wallet addresses", async () => {
  const rows = () =>
    [
      { id: "w1:a:t", wallet_id: "w1" },
      { id: "w2:a:t", wallet_id: "w2" },
    ] as Record<string, unknown>[];
  const reads: unknown[] = [];
  const adminforth = {
    resource: (name: string) => ({
      list: async (filters: unknown) => {
        reads.push([name, filters]);
        return [{ id: "w1", address: "TOurDepositNiLe" }];
      },
    }),
  };
  const hook = transactions("testnet").hooks?.show
    ?.afterDatasourceResponse as unknown as AfterDataSourceResponseFunction[];
  assert.ok(Array.isArray(hook) && hook.includes(annotateOwnWallet as never), "the show page reads its own wallet");
  assert.ok(
    !([] as unknown[]).concat(transactions("testnet").hooks?.list?.afterDatasourceResponse).includes(annotateOwnWallet),
    "a list never does",
  );

  const shown = rows();
  await annotateOwnWallet({
    response: shown,
    adminforth,
    adminUser: { permissions: ["wallet_transactions:show", "field:wallets.address"] },
  } as never);
  assert.deepEqual(
    shown.map((row) => row[OWN_WALLET_ANNOTATION]),
    ["TOurDepositNiLe", null],
  );
  assert.deepEqual(reads, [["wallets", [{ field: "id", operator: "in", value: ["w1", "w2"] }]]]);

  reads.length = 0;
  for (const permissions of [
    ["wallet_transactions:show", "field:wallet_transactions.recipient_address"],
    ["field:deposit_wallets.address"],
    [],
  ]) {
    const withheld = rows();
    await annotateOwnWallet({ response: withheld, adminforth, adminUser: { permissions } } as never);
    assert.ok(
      withheld.every((row) => !(OWN_WALLET_ANNOTATION in row)),
      JSON.stringify(permissions),
    );
  }
  assert.deepEqual(reads, [], "no wallet is read for a session that may not see it");
});

test("the list shows Time, Network, Amount, Counterparty and Status, and the hash only on the detail", () => {
  const resource = transactions("testnet");
  const listed = resource.columns
    .filter((column) => (column.showIn as { list?: unknown } | undefined)?.list !== false)
    .map((column) => column.label);
  assert.deepEqual(listed, ["Time", "Network", "Amount", "Counterparty", "Status"]);
  const state = resource.columns.find((column) => column.name === "state")!;
  assert.deepEqual(
    state.enum?.map((entry) => entry.label),
    ["Pending", "Confirming", "Confirmed", "Reverted"],
  );
});

// Transactions.vue refreshes on the transactions topic; a topic this list's own key cannot open is refused at subscribe.
test("the list's own key opens its live topic, and the generated list it replaced is no longer injected into", () => {
  assert.ok(TOPIC_KEYS.transactions.includes("wallet_transactions:list"));
  assert.equal(transactions("testnet").options?.pageInjections, undefined);
});
