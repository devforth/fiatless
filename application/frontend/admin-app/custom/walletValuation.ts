// What a wallet holds, valued in USD reference rates.
//
// Every figure on the panel is computed here from decimal strings and BigInt.
// The only Number in this file is the bar's geometry, where a pixel is
// approximate anyway; nothing that reaches the screen as a figure passes
// through one.

import {
  addExactDecimals,
  approximateDecimalWeight,
  canonicalExactDecimal,
  multiplyExactDecimals,
} from "./exactDecimal.js";
import { referenceState, type Rate } from "./rates.js";

/**
 * One row of public.wallet_asset_balances as the console endpoint projects it.
 * Every amount is a string on purpose: no balance is ever a JavaScript number,
 * from the SQL cast to the template.
 */
export type AssetBalance = {
  chain_asset_id?: string;
  asset_key: string;
  standard: string;
  decimals: number;
  /** coins.code — migration 15. The join key to a USD rate; `symbol` is not. */
  coin_code: string | null;
  symbol: string;
  asset_name: string;
  logo_url: string | null;
  confirmed_amount: string;
  pending_amount: string;
  transaction_count: string;
  /** Newest block time, not the confirmation worker's stamp. NULL is normal. */
  last_activity_at: string | null;
};

/**
 * Why an asset has no USD figure. Every one of these renders as "Unknown" with
 * the word beside it, because "we could not price this" and "this is worth
 * nothing" must never look the same on a money screen.
 */
export type UnvaluedReason =
  /** The rates request itself failed. Balances are still true. */
  | "unreachable"
  /** The rates service lists no rate for this coin at all. */
  | "unrated"
  /** A rate exists but is not an eligible reference. */
  | "degraded" | "disputed" | "stale" | "unavailable" | "not eligible"
  /** An eligible rate that carries no price, or a price we cannot parse. */
  | "unpriced"
  /** The balance itself did not parse as a decimal. */
  | "unreadable";

export type AssetValue = {
  asset: AssetBalance;
  /**
   * The categorical palette slot this coin owns. Keyed on the coin's own code,
   * so the colour follows the asset and never its rank: adding an asset to a
   * wallet, or a rate going stale, cannot repaint the others.
   */
  hue: number;
  /** The exact USD value, or null when nothing eligible priced it. */
  usd: string | null;
  /** The reference price used, exactly as the backend stated it. */
  price: string | null;
  /** Null exactly when `usd` is not. */
  reason: UnvaluedReason | null;
  /** Fraction of the valued total, 0..1. Bar geometry only, never a figure. */
  share: number;
};

export type WalletValuation = {
  /** Every asset, in the order the endpoint returned it. */
  rows: AssetValue[];
  /** The priced ones, largest first: the stacked bar, in segment order. */
  segments: AssetValue[];
  /** The exact sum of every `usd`. Excludes everything in `unvalued`. */
  total: string;
  /** The assets the total leaves out. A total that hides them would be a lie. */
  unvalued: AssetValue[];
};

/**
 * The coins this system ships with, in registry declaration order
 * (internal/constants/coins.go). The index is the palette slot, so the mapping
 * is a fixed order rather than a cycle: a coin's colour does not depend on
 * which other coins are on screen, on how many there are, or on their sizes.
 *
 * A coin an operator added later is not on this list and takes a slot derived
 * from its own code, which has the same property. Two coins can land on one
 * slot; that is why every swatch is labelled with its symbol, and why the panel
 * is still readable with no colour at all.
 */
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

/** The rate for one coin, or undefined. `null` rates means the request failed. */
function priceOf(
  asset: AssetBalance,
  rates: Rate[] | null,
  now: number,
): { price: string | null; reason: UnvaluedReason | null } {
  if (rates === null) return { price: null, reason: "unreachable" };
  const rate = rates.find((candidate) => candidate.coin_code === asset.coin_code);
  if (!rate || !asset.coin_code) return { price: null, reason: "unrated" };

  const { status, eligible } = referenceState(rate, now);
  if (!eligible) {
    // A fresh, unexpired rate the backend still will not quote on lands here.
    // Reporting "fresh" beside "Unknown" would read as a contradiction.
    return { price: null, reason: status === "fresh" ? "not eligible" : status };
  }
  if (rate.price === null || rate.price === "") return { price: null, reason: "unpriced" };
  return { price: rate.price, reason: null };
}

/**
 * Values a wallet's confirmed balances at the USD reference rates.
 *
 * Pending amounts are deliberately excluded: they are not held yet, and a total
 * that counted them would move when a transaction reverted.
 *
 * An asset with no usable rate is NEVER dropped. It comes back in `rows` with a
 * reason, and in `unvalued` so the panel can say how many assets the total
 * leaves out. A total that quietly omits half the wallet is worse than no total.
 */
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
      return { asset, hue, usd: null, price: null, reason: "unreadable", share: 0 };
    }
    // Holding none of an asset is worth nothing whatever its rate does, so a
    // zeroed-out asset is valued rather than counted as one we could not price.
    // Otherwise every swept wallet would cry wolf whenever a rate went stale.
    if (amount === "0") {
      return { asset, hue, usd: "0", price: null, reason: null, share: 0 };
    }

    const { price, reason } = priceOf(asset, rates, now);
    if (price === null) return { asset, hue, usd: null, price: null, reason, share: 0 };
    try {
      return { asset, hue, usd: multiplyExactDecimals(amount, price), price, reason: null, share: 0 };
    } catch {
      return { asset, hue, usd: null, price: null, reason: "unpriced", share: 0 };
    }
  });

  const valued = rows.filter((row) => row.usd !== null);
  const total = valued.reduce((sum, row) => addExactDecimals(sum, row.usd), "0");

  // Geometry, not arithmetic — the only Numbers on this path. A stacked bar can
  // draw no negative part, so the shares are denominated by what is actually
  // drawn: a wallet whose fees outran its credits would otherwise be told its
  // one visible segment is a percentage of a smaller total than it is.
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
  };
}
