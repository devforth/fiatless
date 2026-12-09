// Deposit toasts: what a treasury top-up's change of stage says, once per tab, never on a reload or a repeated signal.
import { networkTitle } from "../shared/chainHue.js";
import { formatAssetAmount } from "../shared/exactDecimal.js";

/** A row of GET /admin/api/receive/arrivals. */
export type Arrival = {
  id: string;
  asset_id: string;
  chain_name: string | null;
  network: string | null;
  symbol: string | null;
  amount: string;
  stage: "seen" | "credited" | "needs_count" | "confirmed";
};

export type Toast = { variant: "info" | "success" | "warning"; message: string };
/** What this tab last saw of each top-up: its stage, by transaction and asset. */
export type Seen = ReadonlyMap<string, Arrival["stage"]>;

const keyOf = (arrival: Arrival) => `${arrival.id}:${arrival.asset_id}`;

const DIALOGS = '[role="dialog"], dialog[open], [aria-modal="true"]';

/** A toast would cover an open dialog's buttons; a closed one, which AdminForth keeps in every page hidden, holds nothing. */
export function dialogOpen(page: Pick<ParentNode, "querySelectorAll">): boolean {
  return [...page.querySelectorAll(DIALOGS)].some((element) => element.checkVisibility());
}

/** The first read is the baseline: what was already there when the tab opened says nothing. */
export function baseline(arrivals: Arrival[]): Seen {
  return new Map(arrivals.map((arrival) => [keyOf(arrival), arrival.stage]));
}

function message(arrival: Arrival): Toast {
  const shown = formatAssetAmount(arrival.amount);
  const amount = `+${shown.text}${shown.truncated ? "…" : ""}${arrival.symbol ? ` ${arrival.symbol}` : ""}`;
  if (arrival.stage === "seen")
    return {
      variant: "info",
      message: `Deposit seen: ${amount} on ${networkTitle(arrival.chain_name, arrival.network)}`,
    };
  if (arrival.stage === "credited") return { variant: "success", message: `Deposit credited: ${amount}` };
  if (arrival.stage === "needs_count")
    return { variant: "warning", message: `Deposit confirmed: ${amount}, needs Count` };
  return { variant: "success", message: `Deposit confirmed: ${amount}` };
}

// A new top-up, or one that moved past seen, says its stage once. One that left the read (reverted, or too old) is
// forgotten and never called credited; a repeated read says nothing.
export function nextToasts(seen: Seen, arrivals: Arrival[]): { toasts: Toast[]; seen: Seen } {
  const toasts: Toast[] = [];
  for (const arrival of arrivals) {
    const before = seen.get(keyOf(arrival));
    if (before === arrival.stage || (before !== undefined && before !== "seen")) continue;
    toasts.push(message(arrival));
  }
  return { toasts, seen: baseline(arrivals) };
}
