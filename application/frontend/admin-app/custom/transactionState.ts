// Only "confirmed" is money, and the badge colours say so.

import { formatConfirmationProgress } from "./confirmationProgress.js";
import { TONES, type ConsoleTone } from "./consoleTone.js";

export type TransactionStateBadge = {
  label: string;
  title: string;
  pill: string;
  dot: string;
  tone: ConsoleTone;
};

function badge(tone: ConsoleTone, label: string, title: string): TransactionStateBadge {
  return { label, title, tone, pill: TONES[tone].pill, dot: TONES[tone].dot };
}

const UNKNOWN: Omit<TransactionStateBadge, "label"> = {
  title: "Unknown state.",
  tone: "neutral",
  pill: TONES.neutral.pill,
  dot: TONES.neutral.dot,
};

const BADGES: Record<string, TransactionStateBadge> = {
  detected: badge("neutral", "Pending", "Seen on chain, no confirmations yet."),
  confirming: badge("warning", "Confirming", "Gaining confirmations."),
  confirmed: badge("positive", "Confirmed", "Final. Only confirmed money counts."),
  reverted: badge("negative", "Reverted", "Dropped by a reorg; it did not happen."),
};

// An unknown state renders verbatim in neutral, so a new upstream state is noticed, not hidden.
export function transactionStateBadge(state: unknown): TransactionStateBadge {
  if (typeof state !== "string" || state.length === 0) {
    return { ...UNKNOWN, label: "—" };
  }
  return BADGES[state] ?? { ...UNKNOWN, label: state };
}

/** Mirrors the chain_transactions.state CHECK, in lifecycle order. */
export const TRANSACTION_STATES = ["detected", "confirming", "confirmed", "reverted"] as const;

const IN_FLIGHT = new Set(["detected", "confirming"]);

const EMPTY_HEADLINES = new Set(["- / -", "Phase unavailable"]);

export type TransactionStateSummary = TransactionStateBadge & {
  /** "10 of 25", or "Included → Finalized" on a chain that counts phases. Null when settled. */
  detail: string | null;
};

export function transactionStateSummary(record: Record<string, unknown>): TransactionStateSummary {
  const badge = transactionStateBadge(record?.state);
  if (!IN_FLIGHT.has(String(record?.state))) {
    return { ...badge, detail: null };
  }
  const { headline } = formatConfirmationProgress(record ?? {});
  return { ...badge, detail: EMPTY_HEADLINES.has(headline) ? null : headline.replace(" / ", " of ") };
}
