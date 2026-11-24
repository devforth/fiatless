// Topping up the treasury: who may, and what a page says when the treasury cannot fund its queued payouts.

export const RECEIVE_KEY = "custom:treasury.receive";
export const TOP_UP = "Top up";
export const ASK_TO_TOP_UP = "Ask an admin to top up";

// shortcut: payable nets one payout's network fee, so a queue of several also needs each further one's ("plus fees");
// exact for one payout. Upgrade by pricing the queue with each lane's fee ceiling in the backend's treasury overview.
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
