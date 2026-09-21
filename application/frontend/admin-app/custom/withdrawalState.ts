// Describe the recorded lifecycle without promoting a hash, a node response
// or a failure code into stronger chain evidence than the backend supplies.

import { TONES, type ConsoleTone } from "./consoleTone.js";

export type WithdrawalView = {
  /** The status word, as an operator should read it. */
  label: string;
  tone: ConsoleTone;
  pill: string;
  dot: string;
  /**
   * Whether this withdrawal's bytes could be on a chain.
   *
   * The distinction the list has to make and never did: a payout that was
   * never signed and one that was broadcast and lost look the same in a
   * `failed` row, and only one of them can double-spend if it is re-armed.
   */
  chainProof: string;
  /** One line: why it is here, and what to do. Empty when nothing is wrong. */
  why: string;
  /**
   * The same finding in one clause, for a list cell.
   *
   * A list row is 38px on the boards and the full sentence wraps to six lines
   * in a 130px column, which turns a six-row queue into a page of prose. The
   * short form carries the FINDING — money moved or did not — and the record
   * page carries the instruction.
   */
  shortWhy: string;
};

/**
 * Every failure code the outbound lanes can write, with what it means.
 *
 * Gathered from the writers, not from the values present in one database:
 * outbound/recovery.go (attempts_exhausted), outbound/claim.go and
 * settlement.go (the rest), and the per-family stores. A code that is not here
 * still renders — as itself, under the negative tone — because a failure this
 * console cannot explain is the one most worth seeing verbatim.
 */
const FAILURES: Record<string, { why: string; short: string; broadcast: boolean; chainProof?: string }> = {
  attempts_exhausted: {
    short: "All retries used · no chain payment recorded",
    why:
      "Every retry was used. The lane recorded that no signed transaction reached the chain "
      + "and released the payout's holds. This payout will not retry automatically.",
    broadcast: false,
    // FailExhausted also closes accepted broadcasts that expired unincluded;
    // it does not mean no bytes were ever sent to a node.
    chainProof: "No chain payment recorded",
  },
  insufficient_balance: {
    short: "Confirmed ledger balance was insufficient",
    why:
      "The confirmed ledger balance could not cover the reservation when the payout was claimed. "
      + "Nothing was sent. Review the available balance and the requested amount.",
    broadcast: false,
  },
  signing_failed: {
    short: "Could not be signed · funds untouched",
    why: "The transaction could not be signed. Nothing reached the network.",
    broadcast: false,
  },
  rejected_before_send: {
    short: "Refused before sending · funds untouched",
    why: "Refused before any bytes left this process. Nothing reached the network.",
    broadcast: false,
  },
  node_rejected: {
    short: "Node refused the transaction",
    why: "The node refused a broadcast. Check its recorded response and any transaction hash before treating the payout as unpaid.",
    broadcast: true,
    chainProof: "Node rejected broadcast",
  },
  protocol_execution_failed: {
    short: "Contract call failed on chain · fee spent",
    why: "The chain accepted the transaction and the contract call failed. The fee was spent.",
    broadcast: true,
  },
  send_outcome_unknown: {
    short: "Node never answered · MAY be on chain",
    why:
      "The send neither succeeded nor failed — the node never answered. The transaction MAY be "
      + "on the network. Check chain inclusion before submitting another payout.",
    broadcast: true,
  },
  expired: {
    short: "Expired before confirming",
    why: "The signed transaction passed its expiry without confirming. Its bytes can no longer be included.",
    broadcast: true,
  },
  unsigned_claim_lease_expired: {
    short: "Signing lease lapsed · funds untouched",
    why: "The signing lease lapsed before anything was signed. Nothing reached the network.",
    broadcast: false,
  },
  reconciliation_lease_expired: {
    short: "Operator case lease lapsed",
    why: "An operator case was open and its lease lapsed. The case decides what happens next.",
    broadcast: true,
  },
};

const STATUSES: Record<string, { label: string; tone: ConsoleTone; chainProof: string }> = {
  queued: { label: "Queued", tone: "neutral", chainProof: "Not signed yet" },
  signing: { label: "Signing", tone: "neutral", chainProof: "Chain outcome not yet known" },
  broadcast: { label: "Broadcast", tone: "warning", chainProof: "Sent, not yet confirmed" },
  confirming: { label: "Confirming", tone: "warning", chainProof: "On chain, below the policy" },
  confirmed: { label: "Paid", tone: "positive", chainProof: "Confirmed on chain" },
  failed: { label: "Failed", tone: "negative", chainProof: "No chain outcome recorded" },
  operator_attention: {
    label: "Needs an operator",
    tone: "negative",
    chainProof: "Unresolved — see the case",
  },
};

/** How one withdrawal row should read. */
export function withdrawalView(record: Record<string, unknown>): WithdrawalView {
  const status = typeof record?.status === "string" ? record.status : "";
  const code = typeof record?.failure_code === "string" ? record.failure_code : "";
  const known = STATUSES[status];
  const label = known?.label ?? (status || "—");
  const tone: ConsoleTone = known?.tone ?? "neutral";

  const failure = code ? FAILURES[code] : undefined;
  // A signed transaction already has a hash before a node accepts it. Only
  // the confirmed/confirming states establish inclusion from this record.
  const hash = typeof record?.tx_hash === "string" ? record.tx_hash : "";
  let chainProof = known?.chainProof ?? "No answer";
  if (hash && status !== "confirmed" && status !== "confirming") {
    chainProof = "Hash recorded — verify on chain";
  } else if (failure) {
    chainProof = failure.chainProof ?? (failure.broadcast ? "May be on chain — check its outcome" : "Never broadcast");
  }

  let why = failure?.why ?? "";
  let shortWhy = failure?.short ?? "";
  if (hash && failure && !failure.broadcast) {
    why = "The record includes a transaction hash alongside a failure reported before payment. Check its chain outcome before taking further action.";
    shortWhy = "Failure has a hash · verify chain outcome";
  }
  if (code && !failure) {
    // Verbatim, and named as unrecognised. Printing a familiar sentence for a
    // code this console has never seen would be asserting something about
    // money that nobody checked.
    why = `Failed with '${code}', which this console does not have a description for. Read failure_message.`;
    shortWhy = `'${code}' — not described here`;
  }

  return {
    label,
    tone,
    pill: TONES[tone].pill,
    dot: TONES[tone].dot,
    chainProof,
    why,
    shortWhy,
  };
}

/** "3 / 10", with the exhausted case flagged for its own colour. */
export function attemptsView(
  record: Record<string, unknown>,
): { text: string; exhausted: boolean } {
  const used = Number(record?.attempt_count ?? 0);
  const max = Number(record?.max_attempts ?? 0);
  if (!Number.isFinite(used) || !Number.isFinite(max) || max <= 0) {
    return { text: "—", exhausted: false };
  }
  return { text: `${used} / ${max}`, exhausted: used >= max };
}
