import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import {
  assetStateLabel,
  buildAdmitRequest,
  buildCoinRequest,
  buildEnableRequest,
  canEnable,
  deriveCoinCode,
  describeAdmitResult,
  identityOf,
  prefillFor,
  reasonError,
  serverListingNote,
  suggestCoin,
  type CoinRow,
  type TokenDescription,
} from "./addToken.js";

const source = (file: string) => readFileSync(new URL(`./${file}`, import.meta.url), "utf8");

test("mainnet names the CLI that lists and enables tokens instead of the console's doors; elsewhere nothing", () => {
  const note = serverListingNote({ mode: "mainnet" });
  assert.equal(note, "On mainnet, networks and assets come from the server: list a token there with fiatless admit-asset, " +
    "then fiatless enable-asset, as section 5 of the mainnet launch checklist shows.");
  assert.equal(serverListingNote({ mode: " MAINNET " }), note);
  // Testnet keeps its doors, as does a mode the console cannot read.
  for (const meta of [{ mode: "testnet" }, {}, null, undefined, { mode: "main" }]) {
    assert.equal(serverListingNote(meta), "", JSON.stringify(meta));
  }
});

test("on mainnet every listing door hides itself, and each page that held one says where listing happens", () => {
  for (const [file, gate] of [
    ["AddEVMChain.vue", /const mayConfigure = computed\(\(\) => !serverListingNote\(runtimeModeMeta\(core\.config\)\) && can\(props\.adminUser, 'custom:blockchains\.configure'\)\);/],
    ["AddToken.vue", /const mayConfigure = computed\(\(\) => !serverListingNote\(runtimeModeMeta\(core\.config\)\) && can\(props\.adminUser, "custom:blockchains\.configure"\)\);/],
    ["AssetsPanel.vue", /const mayConfigure = computed\(\(\) => !listingNote\.value && can\(props\.adminUser, "custom:blockchains\.configure"\)\);/],
    ["NewAsset.vue", /const mayCreate = computed\(\(\) => !serverListingNote\(runtimeModeMeta\(core\.config\)\) && can\(props\.adminUser, "coins:create"\)\);/],
  ] as const) {
    const page = source(file);
    assert.match(page, /const core = useCoreStore\(\);/, file);
    assert.match(page, gate, `${file} still offers its door on mainnet`);
  }
  assert.match(source("AddEVMChain.vue"), /<span v-if="mayConfigure"/);
  assert.match(source("AddToken.vue"), /<span v-if="mayConfigure"/);
  assert.match(source("NewAsset.vue"), /<span v-if="mayCreate" class="block">/);
  const panel = source("AssetsPanel.vue");
  assert.match(panel, /const listingNote = computed\(\(\) => serverListingNote\(runtimeModeMeta\(core\.config\)\)\);/);
  assert.match(panel, /<button v-if="mayConfigure && canEnable\(asset\.state\)"/);
  assert.match(panel, /<p v-if="listingNote && assets\.some\(\(asset\) => canEnable\(asset\.state\)\)"[^>]*>\{\{ listingNote \}\}<\/p>/,
    "an asset waiting to be enabled on mainnet gets no word on how");

  const networks = source("Blockchains.vue");
  assert.match(networks, /const modeMeta = computed\(\(\) => runtimeModeMeta\(core\.config\)\);/);
  assert.match(networks, /const listingNote = computed\(\(\) => serverListingNote\(modeMeta\.value\)\);/);
  assert.match(networks, /<p v-if="listingNote"[^>]*>\{\{ listingNote \}\}<\/p>/);
  const assets = source("Coins.vue");
  assert.match(assets, /const listingNote = computed\(\(\) => serverListingNote\(runtimeModeMeta\(core\.config\)\)\);/);
  assert.match(assets, /<p v-if="listingNote"[^>]*>\{\{ listingNote \}\}<\/p>/);
  // The Assets page's two doors: Add token in the top bar, New asset in More. Each also keeps its own gate above.
  assert.match(assets, /const mayAddToken = computed\(\(\) => !listingNote\.value && can\(user\.value, "custom:blockchains\.configure"\) && mayPrices\.value\);/,
    "Add token still shows on mainnet");
  assert.match(assets, /<template v-if="mayAddToken" #actions><AddToken :admin-user="user" trigger="button" @done="refresh\(true\)" \/><\/template>/);
  assert.match(assets, /<li><NewAsset :admin-user="user" @done="refresh\(true\)" \/><\/li>/);
  assert.match(source("NewAsset.vue"), /fetch\("\/admin\/api\/coins", \{\s*method: "POST"/);
});

test("the Networks page's one Add menu holds both doors and shows only where a door would open", () => {
  const networks = source("Blockchains.vue");
  assert.match(networks, /const mayAdd = computed\(\(\) => !listingNote\.value && can\(user\.value, "custom:blockchains\.configure"\)\);/);
  assert.match(networks, /<template v-if="mayAdd" #actions>/);
  const menu = networks.slice(networks.indexOf('id="network-add"'), networks.indexOf("</ul>", networks.indexOf('id="network-add"')));
  assert.match(menu, /<li><AddEVMChain :admin-user="user" \/><\/li>/);
  assert.match(menu, /<li><AddToken :admin-user="user" \/><\/li>/);
  // Each item is its dialog's trigger, so each door keeps its own dialog, route and audit.
  assert.match(source("AddEVMChain.vue"), /<template #trigger>\s*<button type="button" class="s-item" @click="openDialog">Add EVM chain<\/button>/);
  const token = source("AddToken.vue");
  const trigger = token.slice(token.indexOf("<template #trigger>"), token.indexOf("</template>", token.indexOf("<template #trigger>")));
  assert.match(trigger, /<button v-else type="button" class="s-item" @click="openDialog">Add token<\/button>/);
  // The Assets page's top bar opens the same dialog from a button; the menu item stays the default.
  assert.match(trigger, /<button v-if="trigger === 'button'" type="button" class="s-btn" aria-haspopup="dialog" @click="openDialog">/);
  assert.match(token, /withDefaults\(defineProps<\{ adminUser\?: unknown; trigger\?: "item" \| "button" \}>\(\), \{ adminUser: undefined, trigger: "item" \}\)/);
  assert.match(source("AddEVMChain.vue"), /fetch\('\/admin\/api\/blockchains', \{/);
  assert.match(source("AddEVMChain.vue"), />Starts after the next restart</);
  assert.match(source("AddToken.vue"), /fetch\(`\/admin\/api\/blockchains\/\$\{encodeURIComponent\(networkId\.value\)\}\/assets`, postJSON\(admit\.body\)\)/);
});

// Each dialog reads a refusal through errorMessageOf: the backend's envelope, or the console's own sentence.
test("the token, chain, asset and policy dialogs read every refusal through errorMessageOf", () => {
  for (const file of ["AddToken.vue", "AddEVMChain.vue", "NewAsset.vue", "AssetsPanel.vue", "ConfirmationPolicies.vue"]) {
    const text = source(file);
    assert.match(text, /errorMessageOf\((body|data|await response\.json\(\)\.catch\(\(\) => null\)), (response|res|created)\.status\)/, file);
    assert.doesNotMatch(text, /describeErrorText|\b(body|data)\??\.error\b/, file);
  }
  // The coins door answers {data}, as every list does.
  assert.match(source("AddToken.vue"), /coins\.value = coinList\.data \?\? \[\];/);
});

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
  assert.deepEqual(buildAdmitRequest({ ...input, coin: " " }), { ok: false, error: "Choose an asset." });
  assert.deepEqual(buildAdmitRequest({ ...input, contract: "" }), { ok: false, error: "Look the contract up first." });
  for (const decimals of [null, undefined, "6", 6.5, -1, Number.NaN]) {
    assert.equal(buildAdmitRequest({ ...input, decimals }).ok, false, String(decimals));
  }
  assert.equal(reasonError("fine"), null);
});

test("a new coin is the backend's CreateCoinRequestBody with the code normalised and checked by its rule", () => {
  assert.deepEqual(buildCoinRequest({ code: " USDx ", name: " USD X ", symbol: " USDX " }), {
    ok: true,
    body: { code: "usdx", name: "USD X", symbol: "USDX", rate_sources: {} },
  });
  const rule = "code must be 1-64 lowercase letters, digits, '-' or '_'";
  for (const code of ["", "-usd", "usd.e", "us d", "a".repeat(65)]) {
    assert.deepEqual(buildCoinRequest({ code, name: "n", symbol: "s" }), { ok: false, error: rule }, JSON.stringify(code));
  }
  assert.deepEqual(buildCoinRequest({ code: "usdx", name: " ", symbol: "s" }), { ok: false, error: "Name the new asset." });
  assert.deepEqual(buildCoinRequest({ code: "usdx", name: "n", symbol: "" }), { ok: false, error: "Give the new asset a symbol." });
});

test("enabling needs a capability, how it was verified, and a reason", () => {
  const input = { deposit: true, withdraw: false, verified_by: " etherscan, matches tether.to ", reason: " go live " };
  assert.deepEqual(buildEnableRequest(input), {
    ok: true,
    body: { deposit: true, withdraw: false, verified_by: "etherscan, matches tether.to", reason: "go live" },
  });
  assert.deepEqual(buildEnableRequest({ ...input, deposit: false }), {
    ok: false,
    error: "Enable at least one of deposit or withdraw.",
  });
  assert.deepEqual(buildEnableRequest({ ...input, verified_by: "  " }), { ok: false, error: "Say how you verified the contract." });
  assert.deepEqual(buildEnableRequest({ ...input, reason: "" }), { ok: false, error: "A reason is required." });
  assert.equal(canEnable("pending_validation"), true);
  assert.equal(canEnable("pending_backfill"), true);
  for (const state of ["active", "quarantined", "rejected", ""]) assert.equal(canEnable(state), false, state);
});

test("202 is an admission in the backend's own words, 200 an asset already there, and everything else a refusal", () => {
  assert.deepEqual(
    describeAdmitResult(202, { chain_asset_id: "a", revision: 7, asset_count: 3, already_admitted: false, status: "adopted", message: "DFCN is admitted on Tron (NILE) and the scanner already decodes it." }),
    { ok: true, message: "DFCN is admitted on Tron (NILE) and the scanner already decodes it." },
  );
  const adopted = describeAdmitResult(202, { chain_asset_id: "a", revision: 7, status: "adopted" });
  assert.equal(adopted.ok, true);
  assert.doesNotMatch(adopted.message, /estart|evision/);
  const stale = describeAdmitResult(202, { chain_asset_id: "a", revision: 7, status: "pending_restart" });
  assert.equal(stale.ok, true);
  assert.match(stale.message, /Restart the backend/);
  assert.doesNotMatch(stale.message, /evision/);
  const already = describeAdmitResult(200, { chain_asset_id: "a", revision: 6, already_admitted: true, status: "admitted" });
  assert.equal(already.ok, true);
  assert.equal(already.message, "Already admitted; nothing changed.");
  assert.equal(
    describeAdmitResult(200, { already_admitted: true, status: "admitted", message: "USDT was already admitted on Tron (NILE); nothing changed." }).message,
    "USDT was already admitted on Tron (NILE); nothing changed.",
  );
  // A refusal is the backend's envelope, its reason the code; the console's own routes refuse in a sentence.
  assert.deepEqual(describeAdmitResult(409, { error: { code: "decimals_mismatch", message: "the contract reports 18" }, request_id: "r1" }), {
    ok: false,
    message: "the contract reports 18 (decimals_mismatch)",
  });
  assert.deepEqual(describeAdmitResult(400, { error: { code: "invalid_request", message: "unknown coin" }, request_id: "r1" }),
    { ok: false, message: "unknown coin (invalid_request)" });
  assert.deepEqual(describeAdmitResult(403, { error: "Your role does not hold custom:blockchains.configure" }),
    { ok: false, message: "Your role does not hold custom:blockchains.configure" });
  assert.deepEqual(describeAdmitResult(502, null), { ok: false, message: "The request failed with status 502" });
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

test("an asset state reads as a word, and an unknown one keeps its spelling", () => {
  assert.equal(assetStateLabel("pending_validation"), "Admitted");
  assert.equal(assetStateLabel("pending_backfill"), "Backfilling");
  assert.equal(assetStateLabel("active"), "Active");
  assert.equal(assetStateLabel("frozen_by_something_new"), "frozen_by_something_new");
  assert.equal(assetStateLabel(null), "Unknown");
});
