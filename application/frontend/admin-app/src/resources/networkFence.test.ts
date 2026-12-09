import assert from "node:assert/strict";
import test from "node:test";
import type { AfterDataSourceResponseFunction, BeforeDataSourceRequestFunction } from "adminforth";
import { NO_BLOCKCHAIN } from "../../custom/shared/networkMode.js";
import transactions from "./wallet_transactions.js";
import { annotateNetworks, filterByNetworkMode } from "./networkFence.js";

// list() honours its limit as AdminForth's does, so a capped read misses what sorts past the cap.
const paged = (tables: Record<string, Record<string, unknown>[]>) => ({
  resource: (name: string) => ({
    list: async (_filters: unknown, limit?: number | null) => (tables[name] ?? []).slice(0, limit ?? undefined),
  }),
});

const testnets = Array.from({ length: 1000 }, (_, at) => ({
  id: `testnet-${at}`,
  chain_id: "evm",
  network: "SEPOLIA",
  name: `T${at}`,
}));
const mainnet = { id: "mainnet-late", chain_id: "evm", network: "MAINNET", name: "Late", symbol: "LATE" };

test("the mode fence and the network names read every network, past any page", async () => {
  const adminforth = paged({
    blockchains: [...testnets, mainnet],
    chains: [{ id: "evm", code: "eth", logo_url: "/static/eth.svg" }],
  });
  const query = { filters: [] as unknown[] };
  const fence = filterByNetworkMode("mainnet") as BeforeDataSourceRequestFunction;
  const outcome = await fence({ query, adminforth, filtersTools: { removeTopFilterIfExists: () => {} } } as never);
  assert.deepEqual(outcome, { ok: true });
  assert.deepEqual(
    query.filters,
    [{ field: "blockchain_id", operator: "in", value: ["mainnet-late"] }],
    "a mainnet network past the first page is hidden from the mainnet console",
  );
  assert.notDeepEqual((query.filters[0] as { value: unknown }).value, [NO_BLOCKCHAIN]);

  const rows: Record<string, unknown>[] = [{ blockchain_id: "mainnet-late" }];
  await annotateNetworks(rows, adminforth as never);
  assert.equal(rows[0]._chain_name, "Late");
  assert.equal(rows[0]._chain_code, "eth");
  // A fee is named in the network's own coin.
  assert.equal(rows[0]._native_symbol, "LATE");
  const unknown: Record<string, unknown>[] = [{ blockchain_id: "gone" }];
  await annotateNetworks(unknown, adminforth as never);
  assert.equal(unknown[0]._native_symbol, null);
});

test("both ends are ours even when one address is a wallet on many networks", async () => {
  const sender = "0x52908400098527886E0F7030069857D2E4169EE7";
  const recipient = "0x8617E340B3D01FA5F11F306F4090FD50E238070D";
  // An address is unique per network only: the sender's rows alone outnumber the four probes.
  const wallets = [
    ...Array.from({ length: 6 }, (_, at) => ({ id: `sender-${at}`, address: sender })),
    { id: "recipient", address: recipient },
  ];
  const adminforth = paged({ blockchains: [], chains: [], wallets });
  const rows: Record<string, unknown>[] = [
    { blockchain_id: "x", sender_address: sender, recipient_address: recipient },
  ];
  const hook = transactions("testnet").hooks?.list?.afterDatasourceResponse as AfterDataSourceResponseFunction;
  await hook({ response: rows, adminforth } as never);
  assert.ok(rows[0]._sender_wallet_id);
  assert.equal(rows[0]._recipient_wallet_id, "recipient", "our own address showed as an outside party");
});
