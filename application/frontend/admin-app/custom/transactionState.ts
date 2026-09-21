// How a transaction's state is presented, in one place.
//
// chain_transactions.state is fenced by a CHECK to exactly four values, and
// they are a progression: a transaction is `detected` when the scanner has
// seen it and nothing has confirmed it, `confirming` while it accrues
// confirmations, `confirmed` when the policy's bar is met, and `reverted` when
// a reorg orphaned the block that carried it. Only `confirmed` is money; the
// colours say so.
//
// Shared by the list and show cell and by the recent-transaction panels, so a
// state means the same thing everywhere it is drawn.

import { formatConfirmationProgress } from "./confirmationProgress.js";
import { TONES, type ConsoleTone } from "./consoleTone.js";

export type TransactionStateBadge = {
  /** What the operator reads. */
  label: string;
  /** What the state means, on hover. */
  title: string;
  /** Tailwind classes for the pill. */
  pill: string;
  /** Tailwind classes for the leading dot. */
  dot: string;
  /** Which of the console's four tones this state takes. */
  tone: ConsoleTone;
};

/** One state's presentation, written as a tone plus its words. */
function badge(tone: ConsoleTone, label: string, title: string): TransactionStateBadge {
  return { label, title, tone, pill: TONES[tone].pill, dot: TONES[tone].dot };
}

const UNKNOWN: Omit<TransactionStateBadge, "label"> = {
  title: "This state is not one this console knows.",
  tone: "neutral",
  pill: TONES.neutral.pill,
  dot: TONES.neutral.dot,
};

const BADGES: Record<string, TransactionStateBadge> = {
  // Neutral, not blue: "seen, nothing proven" is the absence of a state, and
  // the console spends its one interactive colour on links and focus alone.
  detected: badge(
    "neutral",
    "Detected",
    "Seen on chain. No confirmations yet, and not yet spendable.",
  ),
  confirming: badge(
    "warning",
    "Confirming",
    "Accruing confirmations towards this chain's policy.",
  ),
  confirmed: badge(
    "positive",
    "Confirmed",
    "Met the confirmation policy. This is the only state that is money.",
  ),
  reverted: badge(
    "negative",
    "Reverted",
    "A reorg orphaned the block that carried it. The movement did not happen.",
  ),
};

/**
 * The badge for one state value.
 *
 * A value the CHECK does not allow still renders: it keeps its own spelling
 * under the neutral colours rather than being dropped or relabelled. A state
 * this console failed to recognise is worth seeing verbatim -- silently
 * printing nothing, or printing a familiar word, is how a new state added
 * upstream goes unnoticed on a money screen.
 */
export function transactionStateBadge(state: unknown): TransactionStateBadge {
  if (typeof state !== "string" || state.length === 0) {
    return { ...UNKNOWN, label: "—" };
  }
  return BADGES[state] ?? { ...UNKNOWN, label: state };
}

/** Every state the database allows, in the order a transaction passes through them. */
export const TRANSACTION_STATES = ["detected", "confirming", "confirmed", "reverted"] as const;

/**
 * The states still on their way somewhere, and the only ones whose progress
 * tells the operator anything. `confirmed` is already at or past its bar and
 * `reverted` stopped counting, so "25 / 25" and "0 / 25" under those would be
 * decoration on a settled fact.
 */
const IN_FLIGHT = new Set(["detected", "confirming"]);

/** A headline that carries no information, whatever the mode produced it. */
const EMPTY_HEADLINES = new Set(["- / -", "Phase unavailable"]);

export type TransactionStateSummary = TransactionStateBadge & {
  /** "10 / 25", or "Included → Finalized" on a chain that counts phases. Null when settled. */
  detail: string | null;
};

/**
 * The badge for a whole transaction row, progress included.
 *
 * This is what replaced the separate Confirmations column on the list: the
 * count belongs to the state it qualifies, and reading "Confirming" beside a
 * bare "10 / 25" made two columns out of one fact. The show page keeps the
 * fuller cell, which has room for the remaining count, the percentage and the
 * stale marker.
 *
 * The progress text comes from formatConfirmationProgress, so a count chain and
 * a phase chain are rendered by the same code that renders the detailed cell,
 * and neither can drift from the persisted snapshot.
 */
export function transactionStateSummary(record: Record<string, unknown>): TransactionStateSummary {
  const badge = transactionStateBadge(record?.state);
  if (!IN_FLIGHT.has(String(record?.state))) {
    return { ...badge, detail: null };
  }
  const { headline } = formatConfirmationProgress(record ?? {});
  return { ...badge, detail: EMPTY_HEADLINES.has(headline) ? null : headline };
}
