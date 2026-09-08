import assert from "node:assert/strict";
import test from "node:test";

import {
  buildAdmitRequest,
  buildCoinRequest,
  buildEnableRequest,
  canEnable,
  deriveCoinCode,
  describeAdmitResult,
  describeErrorText,
  identityOf,
  prefillFor,
  reasonError,
  suggestCoin,
  type CoinRow,
  type TokenDescription,
} from "./addToken.js";

const coins: CoinRow[] = [
  { id: "c-usdt", code: "usdt", name: "Tether USD", symbol: "USDT" },
  { id: "c-eth", code: "eth", name: "Ether", symbol: "ETH" },
];
const described: TokenDescription = {
  blockchain_id: "2f1d9f38-8b5a-4f2e-9a1c-6d0d2c7b4e11",
  standard: "evm_erc20",
  contract: "0xdac17f958d2ee523a2206206994597c13d831ec7",
  name: "Tether USD",
  symbol: "usdt",
  decimals: 6,
  chain_asset_id: null,
  already_admitted: false,
  state: null,
};

test("a symbol match is a suggestion and never a selection", () => {
  assert.equal(suggestCoin(coins, "usdt"), coins[0], "case-insensitive: the chain says usdt, the coin says USDT");
  assert.equal(suggestCoin(coins, " USDT "), coins[0]);
  assert.equal(suggestCoin(coins, "USDC"), null);
  assert.equal(suggestCoin(coins, ""), null);
  assert.equal(suggestCoin([], "usdt"), null);

  const prefilled = prefillFor(coins, described);
  assert.equal(prefilled.suggestion, coins[0]);
  assert.equal(prefilled.mode, "existing");
  assert.equal(prefilled.coin, "", "a matching symbol preselected the coin");
  assert.deepEqual(prefilled.newCoin, { code: "usdt", name: "Tether USD", symbol: "usdt" });

  const unmatched = prefillFor(coins, { ...described, symbol: "USD.e", name: "Bridged USD" });
  assert.equal(unmatched.suggestion, null);
  assert.equal(unmatched.mode, "new");
  assert.equal(unmatched.coin, "");
  assert.deepEqual(unmatched.newCoin, { code: "usde", name: "Bridged USD", symbol: "USD.e" });
});

test("a coin code is derived lowercase, stripped to [a-z0-9_-], starting with a letter or digit", () => {
  assert.equal(deriveCoinCode("USDT"), "usdt");
  assert.equal(deriveCoinCode("USD.e"), "usde");
  assert.equal(deriveCoinCode(" wETH-2 "), "weth-2");
  assert.equal(deriveCoinCode("$_-x"), "x");
  assert.equal(deriveCoinCode("Ünïcode Ⓣ"), "ncode");
  assert.equal(deriveCoinCode("a".repeat(70)).length, 64);
  assert.equal(deriveCoinCode(""), "");
  assert.equal(deriveCoinCode("---"), "");
});

test("an admission needs a looked-up contract, a chosen coin and a stated reason before any call", () => {
  const input = { contract: described.contract, coin: "usdt", decimals: 6, reason: " USDT on Sepolia for staging " };
  assert.deepEqual(buildAdmitRequest(input), {
    ok: true,
    body: { contract: described.contract, coin: "usdt", decimals: 6, reason: "USDT on Sepolia for staging" },
  });
  assert.deepEqual(buildAdmitRequest({ ...input, reason: "" }), { ok: false, error: "A reason is required." });
  assert.deepEqual(buildAdmitRequest({ ...input, reason: "   " }), { ok: false, error: "A reason is required." });
  assert.deepEqual(buildAdmitRequest({ ...input, reason: "x".repeat(201) }), { ok: false, error: "A reason is at most 200 characters." });
  assert.equal(buildAdmitRequest({ ...input, reason: "x".repeat(200) }).ok, true);
  assert.deepEqual(buildAdmitRequest({ ...input, coin: " " }), { ok: false, error: "Choose the ledger coin this contract is credited as." });
  assert.deepEqual(buildAdmitRequest({ ...input, contract: "" }), { ok: false, error: "Look the contract up first." });
  for (const decimals of [null, undefined, "6", 6.5, -1, Number.NaN]) {
    assert.equal(buildAdmitRequest({ ...input, decimals }).ok, false, String(decimals));
  }
  assert.equal(reasonError("fine"), null);
});

test("a new coin is the backend's CreateCoinRequestBody with the code normalised and checked by its rule", () => {
  assert.deepEqual(buildCoinRequest({ code: " USDx ", name: " USD X ", symbol: " USDX " }), {
    ok: true,
    body: { code: "usdx", name: "USD X", symbol: "USDX", is_active: true, rate_sources: {} },
  });
  const rule = "code must be 1-64 lowercase letters, digits, '-' or '_'";
  for (const code of ["", "-usd", "usd.e", "us d", "a".repeat(65)]) {
    assert.deepEqual(buildCoinRequest({ code, name: "n", symbol: "s" }), { ok: false, error: rule }, JSON.stringify(code));
  }
  assert.deepEqual(buildCoinRequest({ code: "usdx", name: " ", symbol: "s" }), { ok: false, error: "The new coin needs a name." });
  assert.deepEqual(buildCoinRequest({ code: "usdx", name: "n", symbol: "" }), { ok: false, error: "The new coin needs a symbol." });
});

test("enabling needs a capability, how it was verified, and a reason", () => {
  const input = { deposit: true, withdraw: false, sweep: true, verified_by: " etherscan, matches tether.to ", reason: " go live " };
  assert.deepEqual(buildEnableRequest(input), {
    ok: true,
    body: { deposit: true, withdraw: false, sweep: true, verified_by: "etherscan, matches tether.to", reason: "go live" },
  });
  assert.deepEqual(buildEnableRequest({ ...input, deposit: false, sweep: false }), {
    ok: false,
    error: "Enable at least one of deposit, withdraw or sweep.",
  });
  assert.deepEqual(buildEnableRequest({ ...input, verified_by: "  " }), { ok: false, error: "Say how you verified the contract." });
  assert.deepEqual(buildEnableRequest({ ...input, reason: "" }), { ok: false, error: "A reason is required." });
  assert.equal(canEnable("pending_validation"), true);
  assert.equal(canEnable("pending_backfill"), true);
  for (const state of ["active", "quarantined", "rejected", ""]) assert.equal(canEnable(state), false, state);
});

test("a refusal is the stable reason then the backend's words verbatim; anything else its error or status", () => {
  assert.equal(
    describeErrorText(409, { reason: "not_a_token", message: "No token contract answers at this address" }),
    "not_a_token: No token contract answers at this address",
  );
  assert.equal(describeErrorText(409, { reason: "scanner_busy" }), "scanner_busy: The backend refused the request.");
  assert.equal(describeErrorText(409, { message: "raced" }), "refused: raced");
  // A 409 in the coins door's shape (a duplicate) has no reason code: its error is shown as is.
  assert.equal(describeErrorText(409, { error: 'coin "usdx" already exists' }), 'coin "usdx" already exists');
  assert.equal(describeErrorText(400, { error: "invalid contract address" }), "invalid contract address");
  assert.equal(describeErrorText(404, { error: "network not found" }), "network not found");
  assert.equal(describeErrorText(503, null), "HTTP 503");
  assert.equal(describeErrorText(502, { error: "" }), "HTTP 502");
  assert.equal(describeErrorText(500, "bad gateway"), "HTTP 500");
});

test("202 is an admission in the backend's own words, 200 an asset already there, and everything else a refusal", () => {
  // The backend's sentence names the token and the network; the dialog shows
  // it verbatim and never invents a revision number.
  assert.deepEqual(
    describeAdmitResult(202, { chain_asset_id: "a", revision: 7, asset_count: 3, already_admitted: false, status: "adopted", message: "DFCN is admitted on Tron (NILE) and the scanner already decodes it." }),
    { ok: true, message: "DFCN is admitted on Tron (NILE) and the scanner already decodes it." },
  );
  // A 202 with no sentence still reads as the status says: adopted needs no
  // restart, pending_restart does.
  const adopted = describeAdmitResult(202, { chain_asset_id: "a", revision: 7, status: "adopted" });
  assert.equal(adopted.ok, true);
  assert.doesNotMatch(adopted.message, /estart|evision/);
  const stale = describeAdmitResult(202, { chain_asset_id: "a", revision: 7, status: "pending_restart" });
  assert.equal(stale.ok, true);
  assert.match(stale.message, /Restart the backend/);
  assert.doesNotMatch(stale.message, /evision/);
  const already = describeAdmitResult(200, { chain_asset_id: "a", revision: 6, already_admitted: true, status: "admitted" });
  assert.equal(already.ok, true);
  assert.match(already.message, /already admitted on this network; nothing was changed/);
  assert.equal(
    describeAdmitResult(200, { already_admitted: true, status: "admitted", message: "USDT was already admitted on Tron (NILE); nothing changed." }).message,
    "USDT was already admitted on Tron (NILE); nothing changed.",
  );
  assert.deepEqual(describeAdmitResult(409, { reason: "decimals_mismatch", message: "the contract reports 18" }), {
    ok: false,
    message: "decimals_mismatch: the contract reports 18",
  });
  assert.deepEqual(describeAdmitResult(400, { error: "unknown coin" }), { ok: false, message: "unknown coin" });
  // A 200 that does not say already_admitted is not a success the dialog recognises.
  assert.equal(describeAdmitResult(200, { chain_asset_id: "a" }).ok, false);
});

test("an asset's identity is its contract, mint or issuer, whether the JSON arrives parsed or as text", () => {
  assert.equal(identityOf({ contract_address: "0xdac17f958d2ee523a2206206994597c13d831ec7" }), "0xdac17f958d2ee523a2206206994597c13d831ec7");
  assert.equal(identityOf('{"contract_address":"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"}'), "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t");
  assert.equal(identityOf({ token_program_id: "Tokenkeg", mint: "Es9vMFrzaCER" }), "Es9vMFrzaCER");
  assert.equal(identityOf({ currency: "USD", issuer: "rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B" }), "USD:rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B");
  assert.equal(identityOf({ kind: "native" }), "native");
  assert.equal(identityOf('{"kind":"native"}'), "native");
  assert.equal(identityOf(null), "-");
  assert.equal(identityOf({}), "-");
  assert.equal(identityOf("not json"), "not json");
});
