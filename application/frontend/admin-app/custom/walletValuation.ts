// USD valuation of a wallet. Figures stay decimal strings and BigInt; Number is used only for bar geometry.

import {
  addExactDecimals,
  approximateDecimalWeight,
  canonicalExactDecimal,
  multiplyExactDecimals,
} from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";

export type AssetBalance = {
  chain_asset_id?: string;
  asset_key: string;
  standard: string;
  decimals: number;
  /** The join key to a USD rate; `symbol` is not. */
  coin_code: string | null;
  symbol: string;
  asset_name: string;
  logo_url: string | null;
  confirmed_amount: string;
  pending_amount: string;
  transaction_count: string;
  /** Newest block time, not the confirmation worker's stamp. NULL is normal. */
  last_activity_at: string | null;
  /** False means the ledger is a fragment: the balance is shown and flagged, never valued. */
  history_complete: boolean;
  /** The state behind the flag, or null for a wallet nothing tracks. */
  history_sync_status: "pending" | "running" | "completed" | "failed" | null;
};

// Each renders as "Unknown" plus the reason: unpriced must never look like worth nothing.
export type UnvaluedReason =
  | "history incomplete"
  | "unreachable"
  | "unrated"
  | "degraded" | "disputed" | "stale" | "unavailable" | "not eligible"
  | "unpriced"
  | "unreadable";

export type AssetValue = {
  asset: AssetBalance;
  hue: number;
  usd: string | null;
  price: string | null;
  /** Set when `usd` is null, and also beside a provisional `usd` as its caveat. */
  reason: UnvaluedReason | null;
  /** Valued from a degraded rate the backend will not quote on; display only, never a quote. */
  provisional: boolean;
  /** 0..1 of the drawn (positive) total. Geometry only, never a figure. */
  share: number;
};

export type WalletValuation = {
  rows: AssetValue[];
  segments: AssetValue[];
  total: string;
  unvalued: AssetValue[];
  /** Inside `total`, so the panel must disclose them. */
  provisional: AssetValue[];
};

// ApexCharts writes labels into the legend and tooltip as HTML, and no CSP stops a meta refresh there.
export const chartLabel = (text: unknown): string =>
  String(text ?? "").replace(/[&<>"']/g, (char) => `&#${char.charCodeAt(0)};`);

// Index = palette slot, so a coin's colour never depends on what else is on screen; other coins hash their code.
const REGISTRY_COINS = ["trx", "eth", "bnb", "btc", "sol", "xrp", "usdt", "usdc"];

export const HUE_COUNT = REGISTRY_COINS.length;

export function assetHue(coinCode: string | null): number {
  const code = String(coinCode ?? "");
  const known = REGISTRY_COINS.indexOf(code);
  if (known >= 0) return known;
  let hash = 0;
  for (let at = 0; at < code.length; at++) {
    hash = (hash * 31 + code.charCodeAt(at)) % HUE_COUNT;
  }
  return hash;
}

function priceOf(
  asset: AssetBalance,
  rates: Rate[] | null,
  now: number,
): { price: string | null; reason: UnvaluedReason | null; provisional: boolean } {
  if (rates === null) return { price: null, reason: "unreachable", provisional: false };
  const rate = rates.find((candidate) => candidate.coin_code === asset.coin_code);
  if (!rate || !asset.coin_code) return { price: null, reason: "unrated", provisional: false };

  const { status, eligible } = referenceState(rate, now);
  const priced = rate.price !== null && rate.price !== "";
  if (!eligible) {
    // A fresh rate the backend still will not quote on reads as "not eligible", not "fresh".
    const reason = status === "fresh" ? "not eligible" : status;
    // Only degraded (one venue, uncorroborated) earns a provisional figure; disputed, stale and unavailable stay Unknown.
    if (!priced || status !== "degraded") return { price: null, reason, provisional: false };
    return { price: rate.price, reason, provisional: true };
  }
  if (!priced) return { price: null, reason: "unpriced", provisional: false };
  return { price: rate.price, reason: null, provisional: false };
}

// Confirmed balances only: pending would move the total when a transaction reverts.
// An unpriced asset is never dropped, and incomplete history is unknown even when it sums to zero.
export function valueWallet(
  balances: AssetBalance[],
  rates: Rate[] | null,
  now: number,
): WalletValuation {
  const rows = balances.map((asset): AssetValue => {
    const hue = assetHue(asset.coin_code);
    let amount: string;
    try {
      amount = canonicalExactDecimal(asset.confirmed_amount);
    } catch {
      return { asset, hue, usd: null, price: null, reason: "unreadable", provisional: false, share: 0 };
    }
    if (asset.history_complete !== true) {
      return { asset, hue, usd: null, price: null, reason: "history incomplete", provisional: false, share: 0 };
    }
    // Zero is worth zero at any rate; otherwise every swept wallet would flag a stale rate.
    if (amount === "0") {
      return { asset, hue, usd: "0", price: null, reason: null, provisional: false, share: 0 };
    }

    const { price, reason, provisional } = priceOf(asset, rates, now);
    if (price === null) {
      return { asset, hue, usd: null, price: null, reason, provisional: false, share: 0 };
    }
    try {
      const usd = multiplyExactDecimals(amount, price);
      return { asset, hue, usd, price, reason, provisional, share: 0 };
    } catch {
      return { asset, hue, usd: null, price: null, reason: "unpriced", provisional: false, share: 0 };
    }
  });

  const valued = rows.filter((row) => row.usd !== null);
  const total = valued.reduce((sum, row) => addExactDecimals(sum, row.usd), "0");

  // Geometry only. Negative values are not drawn, so shares are of the drawn total.
  const drawn = valued.filter((row) => approximateDecimalWeight(row.usd) > 0 && !row.usd!.startsWith("-"));
  const weight = drawn.reduce((sum, row) => sum + approximateDecimalWeight(row.usd), 0);
  for (const row of drawn) {
    row.share = weight > 0 ? approximateDecimalWeight(row.usd) / weight : 0;
  }

  return {
    rows,
    segments: drawn.sort((a, b) => b.share - a.share),
    total,
    unvalued: rows.filter((row) => row.usd === null),
    provisional: rows.filter((row) => row.provisional),
  };
}

// A history is valued at today's price only: no past price is kept, so every point takes the one that values now.
export function valueAtTodaysPrice(amounts: readonly string[] | null, rate: Rate | undefined, now: number): string[] | null {
  const price = rate?.price;
  if (amounts === null || !rate || !price || !referenceState(rate, now).eligible) return null;
  return amounts.map((amount) => multiplyExactDecimals(amount, price));
}

// A list cell's tooltip: what its total leaves out or rests on. Empty when nothing needs saying.
export function valuationCaveat(valuation: WalletValuation, historySyncStatus: string | null): string {
  if (!valuation.rows.length) return historySyncStatus === "completed" ? "" : "History not synced";
  return [
    ...valuation.unvalued.map((row) => `${row.asset.symbol} not valued: ${row.reason}`),
    ...valuation.provisional.map((row) => `${row.asset.symbol}: provisional rate`),
  ].join("; ");
}
