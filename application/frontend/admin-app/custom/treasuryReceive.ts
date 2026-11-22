// Topping up the treasury: who may, and what a page says when the treasury cannot fund its queued payouts.
import { formatAssetAmount } from "./exactDecimal.js";

export const RECEIVE_KEY = "custom:treasury.receive";
export const TOP_UP = "Top up";
export const ASK_TO_TOP_UP = "Ask someone who can top up the treasury.";

/** Per network and asset: what its queued payouts total above what a payout can take now. */
export type Shortfall = {
  network_id: string;
  asset_id: string;
  symbol: string;
  queued: string;
  queued_count: number;
  payable: string;
  shortfall: string;
};

// shortcut: payable nets one payout's network fee, so a queue of several also needs each further one's; exact for one
// payout. Upgrade by pricing the queue with each lane's fee ceiling in the backend's treasury overview.
export function shortfallLine(item: Shortfall, canTopUp: boolean): { text: string; action: string } {
  const amount = formatAssetAmount(item.shortfall);
  return {
    text: `Treasury short by ${amount.text}${amount.truncated ? "…" : ""} ${item.symbol}${item.queued_count > 1 ? " plus fees" : ""}.`,
    action: canTopUp ? TOP_UP : ASK_TO_TOP_UP,
  };
}
