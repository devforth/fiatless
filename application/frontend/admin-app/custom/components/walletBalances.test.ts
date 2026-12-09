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
const balance = (symbol: string, coin_code: string, confirmed_amount: string) => ({
  asset_key: coin_code,
  standard: "trc20",
  decimals: 6,
  coin_code,
  symbol,
  asset_name: symbol,
  logo_url: null,
  confirmed_amount,
  pending_amount: "0",
  transaction_count: "1",
  last_activity_at: null,
  history_complete: true,
  history_sync_status: "completed",
});

// A token's symbol is whatever its contract says, and ApexCharts writes a chart's labels into the page as HTML.
test("a token's symbol reaches the share chart as text, never as markup", async () => {
  const page = await mountPage("components/WalletBalances.vue", {
    keys: [],
    props: { record: { id: WALLET } },
    routes: {
      [`GET /wallets/${WALLET}/balances`]: {
        body: { balances: [balance('<img src=x onerror="alert(1)">', "evil", "5"), balance("TRX", "trx", "100")] },
      },
      "GET /rates": { body: { quote_currency: "USD", data: [rate("evil", "1"), rate("trx", "0.25")] } },
    },
  });
  const slices: { label: string }[] = page.findComponent({ name: "PieChart" }).props("data");
  assert.deepEqual(
    slices.map((slice) => slice.label),
    ["TRX", "&#60;img src=x onerror=&#34;alert(1)&#34;&#62;"],
  );
});
