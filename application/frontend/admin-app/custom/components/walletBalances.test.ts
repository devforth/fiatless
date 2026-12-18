import { mountPage } from "../standin/mount.js";

import assert from "node:assert/strict";
import test from "node:test";

const WALLET = "b5b50000-0000-4000-8000-0000000000f1";
const LATER = new Date(Date.now() + 60 * 60 * 1000).toISOString();
const rate = (coin_code: string, price: string) => ({
  coin_code,
  price,
  status: "fresh",
  as_of: new Date().toISOString(),
  expires_at: LATER,
  usable_for_quote: true,
});
const balance = (symbol: string, coin_code: string, confirmed_amount: string, chain_asset_id: string) => ({
  chain_asset_id,
  asset_key: coin_code,
  standard: "trc20",
  decimals: 6,
  coin_code,
  symbol,
  asset_name: symbol,
  logo_url: null,
  confirmed_amount,
  pending_amount: "0",
  // The balance's own count leaves reverted transactions out; the list shows them.
  transaction_count: "1",
  last_activity_at: null,
  history_complete: true,
  history_sync_status: "completed",
});

// The pie linked nowhere: each asset is a row with its share of the wallet's value, and its count is the list it opens.
test("each asset's row shows its share of the wallet's value and opens its transactions, counted by that list", async () => {
  const page = await mountPage("components/WalletBalances.vue", {
    keys: ["wallet_transactions:list"],
    props: { record: { id: WALLET } },
    routes: {
      [`GET /wallets/${WALLET}/balances`]: {
        body: { balances: [balance("USDT", "usdt", "300", "a-usdt"), balance("TRX", "trx", "400", "a-trx")] },
      },
      "GET /rates": { body: { quote_currency: "USD", data: [rate("usdt", "1"), rate("trx", "0.25")] } },
    },
    adminForth: (request) => {
      const asset = request.body.filters.find((filter: { field: string }) => filter.field === "chain_asset_id").value;
      return { data: [], total: asset === "a-usdt" ? 3 : 0 };
    },
  });
  const rows = page.findAll("li");
  assert.match(rows[0].text(), /USDT.*3 transactions.*75\.0%/s);
  assert.match(rows[1].text(), /TRX.*0 transactions.*25\.0%/s);
  assert.equal(
    rows[0].find("a").attributes("href"),
    `/admin/resource/wallet_transactions?filter__wallet_id__eq=${encodeURIComponent(JSON.stringify(WALLET))}&filter__chain_asset_id__eq=${encodeURIComponent(JSON.stringify("a-usdt"))}`,
  );
  // Nothing behind it, no link.
  assert.equal(rows[1].find("a").exists(), false);
  assert.match(page.text(), /Balances\s*≈?\s*\$?400/);
  assert.equal(page.find("[role=img]").exists(), false, "no pie");
});

// A token's symbol is whatever its contract says.
test("a token's symbol reaches its row as text, never as markup", async () => {
  const evil = '<img src=x onerror="alert(1)">';
  const page = await mountPage("components/WalletBalances.vue", {
    keys: [],
    props: { record: { id: WALLET } },
    routes: {
      [`GET /wallets/${WALLET}/balances`]: { body: { balances: [balance(evil, "evil", "5", "a-evil")] } },
      "GET /rates": { body: { quote_currency: "USD", data: [rate("evil", "1")] } },
    },
  });
  assert.match(page.find("li").text(), /<img src=x onerror="alert\(1\)">/);
  assert.equal(page.find("li img").exists(), false);
});
