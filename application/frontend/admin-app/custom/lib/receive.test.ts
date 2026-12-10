import assert from "node:assert/strict";
import test from "node:test";

import {
  chosenNetwork,
  findCoins,
  payoutDue,
  preselected,
  receiveCoins,
  sendOnly,
  type ReceiveNetwork,
} from "./receive.js";

const asset = (id: string, coin: string, symbol: string, standard: string, name = "") => ({
  asset_id: id,
  coin_id: coin,
  symbol,
  standard,
  name,
});
const NETWORKS: ReceiveNetwork[] = [
  {
    network_id: "bsc",
    name: "BNB Smart Chain",
    network: "TESTNET",
    chain_code: "bsc",
    assets: [asset("u3", "usdt", "USDT", "evm_bep20"), asset("b1", "bnb", "BNB", "native")],
  },
  {
    network_id: "btc",
    name: "Bitcoin",
    network: "SIGNET",
    chain_code: "bitcoin",
    assets: [asset("b2", "btc", "BTC", "native", "Bitcoin")],
  },
  {
    network_id: "nile",
    name: "Tron",
    network: "NILE",
    chain_code: "tron",
    assets: [asset("t1", "trx", "TRX", "native"), asset("u1", "usdt", "USDT", "tron_trc20", "Tether USD")],
  },
  {
    network_id: "xrp",
    name: "XRPL",
    network: "TESTNET",
    chain_code: "xrpl",
    assets: [asset("x1", "xrp", "XRP", "native")],
  },
];
const coins = receiveCoins(NETWORKS);
const coin = (symbol: string) => coins.find((entry) => entry.symbol === symbol)!;

test("each coin once, natives first, with every network that carries it", () => {
  assert.deepEqual(
    coins.map((entry) => entry.symbol),
    ["BNB", "USDT", "BTC", "TRX", "XRP"],
  );
  assert.deepEqual(
    coin("USDT").networks.map((network) => network.title),
    ["BNB Smart Chain Testnet", "Tron Nile"],
  );
  assert.equal(coin("USDT").name, "Tether USD", "a name any of its assets carries");
  assert.equal(coin("XRP").networks[0].tagged, true, "XRPL says Destination tag: None");
  assert.equal(coin("BTC").networks[0].tagged, false);
});

test("a coin on one network takes it; on several there is no default and no address until one is chosen", () => {
  assert.equal(chosenNetwork(coin("BTC"), null)?.id, "btc");
  assert.equal(chosenNetwork(coin("USDT"), null), null);
  assert.equal(chosenNetwork(coin("USDT"), "xrp"), null, "a network that does not carry the coin is no choice");
  assert.equal(chosenNetwork(coin("USDT"), "nile")?.title, "Tron Nile");
  assert.equal(chosenNetwork(null, "nile"), null);
});

test("a link preselects: a coin, a coin on a network, or a network alone with its native coin", () => {
  assert.deepEqual(preselected(coins, NETWORKS, { coin: "btc", network: "btc" }), { coin: "btc", network: "btc" });
  assert.deepEqual(preselected(coins, NETWORKS, { coin: "usdt" }), { coin: "usdt", network: null });
  assert.deepEqual(preselected(coins, NETWORKS, { coin: "usdt", network: "xrp" }), { coin: "usdt", network: null });
  assert.deepEqual(preselected(coins, NETWORKS, { network: "nile" }), { coin: "trx", network: "nile" });
  for (const query of [{}, { coin: "nope" }, { network: "nope" }, { coin: ["btc"] }]) {
    assert.deepEqual(preselected(coins, NETWORKS, query), { coin: null, network: null }, JSON.stringify(query));
  }
});

test("a payout of the coin waiting on the chosen network's treasury is named by its reference, or counted when several", () => {
  const short = {
    network_id: "btc",
    asset_id: "b2",
    symbol: "BTC",
    queued: "0.0085",
    queued_count: 1,
    payable: "0.0081",
    shortfall: "0.0004",
  };
  const waiting = { id: "w1", status: "queued", chain_asset_id: "b2", external_id: "refund-2291" };
  const due = (extra: Partial<Parameters<typeof payoutDue>[0]> = {}) =>
    payoutDue({
      shortfalls: [short],
      payouts: [waiting, { ...waiting, id: "w2", status: "failed" }],
      networks: NETWORKS,
      coin: coin("BTC"),
      network: coin("BTC").networks[0],
      canOpen: true,
      ...extra,
    });
  assert.deepEqual(due(), { what: "Payout refund-2291", short: "0.0004 BTC short", payout: "w1" });
  assert.deepEqual(
    due({ canOpen: false }),
    { what: "Payout refund-2291", short: "0.0004 BTC short", payout: null },
    "the list, not a page it cannot open",
  );
  assert.deepEqual(due({ payouts: [{ ...waiting, external_id: null }] })?.what, "Payout waiting");
  assert.deepEqual(due({ shortfalls: [{ ...short, queued_count: 3 }] }), {
    what: "3 payouts waiting",
    short: "0.0004 BTC short",
    payout: null,
  });
  assert.equal(
    due({ coin: coin("TRX"), network: coin("TRX").networks[0] }),
    null,
    "another coin's shortfall says nothing here",
  );
  assert.equal(due({ network: null }), null);
});

test("the search finds a coin by symbol or name, and the one warning names coin and network", () => {
  assert.deepEqual(
    findCoins(coins, " tether ").map((entry) => entry.symbol),
    ["USDT"],
  );
  assert.deepEqual(
    findCoins(coins, "b").map((entry) => entry.symbol),
    ["BNB", "BTC"],
  );
  assert.equal(findCoins(coins, "").length, coins.length);
  assert.deepEqual(findCoins(coins, "zzz"), []);
  assert.equal(sendOnly(coin("USDT"), coin("USDT").networks[1]), "Send only USDT on Tron Nile");
});
