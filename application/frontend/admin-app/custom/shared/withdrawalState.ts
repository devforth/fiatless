// Never present a hash, node answer or failure code as stronger chain evidence than the backend recorded.

import { TONES, type ConsoleTone } from "./consoleTone.js";
import { RUNBOOK_BASE } from "./runbooks.js";
import { nodeErrorWords } from "./taskFailure.js";

export type WithdrawalView = {
  label: string;
  tone: ConsoleTone;
  pill: string;
  dot: string;
  /** What the record says about the chain where a hash alone does not; empty when the pill already says it. */
  chainProof: string;
  /** One line under the status of a stuck payout; empty otherwise. */
  reason: string;
  /** The longer explanation behind reason, for a tooltip. */
  why: string;
  /** The node's own answer where why puts it in words: Details shows it (payoutList.ts). */
  raw: string;
};

// Codes the outbound lanes write (recovery.go, claim.go, settlement.go, family stores); unknown ones render verbatim.
const FAILURES: Record<string, { reason: string; why: string; broadcast: boolean; chainProof?: string }> = {
  attempts_exhausted: {
    reason: "Gave up after all retries",
    why: "Every retry was used. No chain payment was recorded, and the payout's holds were released. It will not retry automatically.",
    broadcast: false,
    // FailExhausted also closes expired, unincluded broadcasts: it does not mean no bytes were sent.
    chainProof: "No chain payment recorded",
  },
  insufficient_balance: {
    reason: "Not enough confirmed balance",
    why: "The ledger balance could not cover it. Nothing was sent.",
    broadcast: false,
  },
  signing_failed: {
    reason: "Could not be signed · funds untouched",
    why: "The transaction could not be signed. Nothing reached the network.",
    broadcast: false,
  },
  rejected_before_send: {
    reason: "Refused before sending · funds untouched",
    why: "Refused before sending. Nothing reached the network.",
    broadcast: false,
  },
  node_rejected: {
    reason: "Node refused the transaction",
    why: "The node refused a broadcast. Check its recorded response and any transaction hash before treating the payout as unpaid.",
    broadcast: true,
    chainProof: "Node rejected broadcast",
  },
  protocol_execution_failed: {
    reason: "Contract call failed on chain · fee spent",
    why: "The chain accepted the transaction and the contract call failed. The fee was spent.",
    broadcast: true,
  },
  send_outcome_unknown: {
    reason: "Node never answered · MAY be on chain",
    why: "The node never answered, so the transaction MAY be on the network. Check chain inclusion before submitting another payout.",
    broadcast: true,
  },
  unsigned_claim_lease_expired: {
    reason: "Never signed · funds untouched",
    why: "Never signed. Nothing reached the network.",
    broadcast: false,
  },
  reconciliation_lease_expired: {
    reason: "Operator case lapsed",
    why: "An open operator case decides what happens next.",
    broadcast: true,
  },
  network_not_wired: {
    reason: "No sender for this network · funds untouched",
    why: "No payout sender runs for this network. Nothing was signed or sent.",
    broadcast: false,
  },
  failed_by_operator: {
    reason: "Not paid · ended by an operator",
    why: "An operator ended this payout because the treasury did not pay it. Nothing it signed can land; its amount and fee are available again.",
    // An earlier send may have gone out before the chain proved it absent.
    broadcast: true,
    chainProof: "No chain payment recorded",
  },
  // A dry run before signing refused these (treasurycustody/custody.go).
  token_refuses_the_treasury: {
    reason: "Token refuses the treasury · funds untouched",
    why: "The token refuses every transfer from the treasury, as under its issuer's freeze or a pause, so it was never signed and paid no fee. Its payouts fail until the token accepts the treasury's own transfer again. Settle it with the issuer.",
    broadcast: false,
  },
  token_refuses_the_transfer: {
    reason: "Token refuses this transfer · funds untouched",
    why: "The token refuses this destination or amount, as under its issuer's blacklist, though the treasury may send, so it was never signed and paid no fee. Check the destination with the token's issuer before paying it again.",
    broadcast: false,
  },
  node_refuses_the_transfer: {
    reason: "Node refused its dry run · funds untouched",
    why: "The network's node would refuse this payout, so it was never signed and paid no fee. The server log names the node's answer (\"the node refuses a payout\"); its payouts fail until a payout's dry run passes.",
    broadcast: false,
  },
  // XRPL refuses these for the destination (xrploutbound/runner.go destinationRefusals and processFundable).
  destination_account_below_reserve: {
    reason: "Too small to open the account · funds untouched",
    why: "The destination account does not exist yet, and a payment that opens it must carry at least the network's base reserve, so it was never signed and paid no fee. Send at least the reserve, or ask the recipient to open the account first.",
    broadcast: false,
  },
  destination_account_not_found: {
    reason: "No such destination account · funds untouched",
    why: "The destination account does not exist, and only an XRP payment of at least the network's base reserve opens one, so it was never signed and paid no fee. Check the address with the recipient.",
    broadcast: false,
  },
  destination_tag_required: {
    reason: "Destination needs a tag · funds untouched",
    why: "The destination account takes only payments that carry a destination tag, so it was never signed and paid no fee. Ask the recipient for its tag and request the payout again with it.",
    broadcast: false,
  },
  destination_refuses_the_sender: {
    reason: "Recipient refuses the treasury · funds untouched",
    why: "The destination account takes payments only from senders it has authorized, and the treasury is not one, so it was never signed and paid no fee. Ask the recipient to authorize the treasury, then request the payout again.",
    broadcast: false,
  },
  destination_is_the_treasury: {
    reason: "Pays the treasury itself · funds untouched",
    why: "The destination is the treasury the payout leaves, and the XRP Ledger takes no payment to its own sender, so it was never signed and paid no fee. Check the address with whoever requested it.",
    broadcast: false,
  },
  amount_below_dust_limit: {
    reason: "Below the dust limit · funds untouched",
    why: "The amount is below the destination's dust limit, which no Bitcoin node relays, so it was never sent.",
    broadcast: false,
  },
  // After a restore, the lost database may have sent the payout an operator rejected here.
  rejected_by_operator: {
    reason: "Rejected by an operator",
    why: "An operator rejected this payout while it waited for approval. The merchant was told it failed.",
    broadcast: true,
    chainProof: "No chain payment recorded",
  },
  // The merchant API's word for a failure with no recorded reason; the database always records one.
  payout_failed: {
    reason: "Failed",
    why: "The payout failed without a recorded reason. Check its chain outcome before paying it again.",
    broadcast: true,
  },
};

export const PAYOUT_FAILURE_CODES = Object.keys(FAILURES);

const STATUSES: Record<string, { label: string; tone: ConsoleTone }> = {
  needs_approval: { label: "To approve", tone: "warning" },
  queued: { label: "Queued", tone: "neutral" },
  signing: { label: "Signing", tone: "neutral" },
  broadcast: { label: "Sent", tone: "warning" },
  confirming: { label: "Confirming", tone: "warning" },
  confirmed: { label: "Confirmed", tone: "positive" },
  failed: { label: "Failed", tone: "negative" },
};

const IN_FLIGHT = new Set(["needs_approval", "queued", "signing", "broadcast", "confirming"]);

// A payout the install's approval held (needs_approval): its reason names the limit it would pass.
const APPROVAL_WHY =
  "The install holds a payout over its limits, or one that needs a fresh USD price and has none, until an " +
  "operator approves it. Nothing is reserved or sent until then; a rejection fails it and tells the merchant.";

// How the reason of a payout recovery-accept sent to approval begins (restoredPayoutReason in recovery.go).
const RESTORED = "a backup was restored";
const RESTORED_WHY =
  "The lost database may have sent it already. Ask the merchant whether it was paid before you approve it, and " +
  "reject it only once the merchant knows.";

const text = (value: unknown) => (typeof value === "string" ? value : "");

const TREASURY_WAIT = "Waiting for treasury funds";
const REFUNDED = "No attempt was spent and nothing was charged.";
const QUEUE_RUNBOOK = `${RUNBOOK_BASE}/payouts#withdrawalsnotleavingthequeue`;
const NODE_WAIT = {
  reason: "Waiting for the node",
  why: `The network's node did not answer what this payout needs. ${REFUNDED} It goes out once the node answers (${QUEUE_RUNBOOK}).`,
};
const SCANNED_BLOCK = "Waiting for the scanner's next block";
const SCANNER_RUNBOOK = `${RUNBOOK_BASE}/scanners#scannerbehindhead`;

// Codes the payout lanes stamp on a queued payout that waits rather than fails; the merchant API reads the refunded
// ones as network_unavailable (repositories/external_api.go NetworkBackPressureCodes). Each code the backend lists in
// api/facts.json payout_waiting_codes needs a line here (withdrawalState.test.ts).
const WAITING: Record<string, { reason: string; why: string }> = {
  treasury_reserve_insufficient: {
    reason: TREASURY_WAIT,
    why: "Sending now would dip into the XRPL account reserve. It goes out once the treasury has enough above it.",
  },
  treasury_rent_exempt_minimum_insufficient: {
    reason: TREASURY_WAIT,
    why: "Sending now would take the Solana treasury below its rent-exempt minimum. It goes out once funds arrive.",
  },
  treasury_funds_insufficient: {
    reason: TREASURY_WAIT,
    why: "The treasury cannot fund it yet. It goes out once the treasury holds enough.",
  },
  treasury_nonce_drift: {
    reason: "Waiting for the treasury's nonce",
    why: `The node reports a treasury transaction pending that this gateway did not send, so a payout signed now could wait behind a nonce nothing fills. ${REFUNDED} It goes out once that transaction is mined or dropped (${RUNBOOK_BASE}/payouts#treasurynoncedrift).`,
  },
  network_fee_above_limit: {
    reason: "Waiting for the network fee to fall",
    why: `At today's network price its fee would pass what this deployment may sign. ${REFUNDED} It goes out once the price falls or the limit is raised (${RUNBOOK_BASE}/payouts#payoutsoverthefeelimit).`,
  },
  fee_below_node_floor: {
    reason: "Waiting for the network fee to fall",
    why: `The node asks a higher fee than this deployment pays. ${REFUNDED} It goes out once the fee falls or the setting is raised (${QUEUE_RUNBOOK}).`,
  },
  rpc_estimate_failed: {
    reason: "Waiting for the node",
    why: `The node did not answer this payout's fee estimate. ${REFUNDED} It goes out once the node answers (${QUEUE_RUNBOOK}).`,
  },
  canonical_checkpoint_unavailable: {
    reason: "Waiting for the scanner",
    why: `The network's scanner is too far behind for a payout to be signed safely. ${REFUNDED} It goes out once the scanner catches up (${SCANNER_RUNBOOK}).`,
  },
  signing_interrupted: {
    reason: "Waiting to sign again",
    why: `A cycle ended before its signing finished. ${REFUNDED} It goes out once a cycle finishes; if every cycle ends so, the database answers slower than a payout's cycle (${QUEUE_RUNBOOK}).`,
  },
  // Both sign under a block the scanner has read, never the node's word alone.
  reference_block_unavailable: {
    reason: SCANNED_BLOCK,
    why: `A Tron payout signs under the newest block the scanner has read, and it held none close enough to the node's head, or the node did not answer. ${REFUNDED} It goes out once both are ready (${SCANNER_RUNBOOK}).`,
  },
  blockhash_unavailable: {
    reason: SCANNED_BLOCK,
    why: `A Solana payout signs under a block the scanner has read, and the newest one is too old to sign under or was signed under already. ${REFUNDED} It goes out once the scanner reads the next block (${SCANNER_RUNBOOK}).`,
  },
  // Set aside with its holds and an operator case (xrploutbound/worker.go holdForOperator).
  xrpl_sequence_used_unseen: {
    reason: "Set aside for an operator",
    why: `The treasury used this payout's XRPL sequence for a transaction the scanner never saw, so an earlier send of it may have landed. It keeps its holds and is not sent again until an operator finds the treasury's transaction at that sequence on an explorer and says in Details whether it paid this payout (${RUNBOOK_BASE}/payouts#stuck-payout).`,
  },
  // Requeued after the node refused its send, the attempt spent; Bitcoin keeps the coins those bytes spend.
  node_rejected: {
    reason: "Node refused its send · sending again",
    why: "The network's node refused the payout's signed transaction, and that attempt was spent. It is sent again after a pause, until its attempts run out. A Bitcoin payout keeps the coins it signed, since those bytes may still be mined.",
  },
  destination_token_account_unknown: NODE_WAIT,
  send_outcome_unknown: NODE_WAIT,
  node_not_ready: NODE_WAIT,
  validated_ledger_unchanged: NODE_WAIT,
};

export const PAYOUT_WAITING_CODES = Object.keys(WAITING);

// Why a queued payout waits as the merchant API's waiting_reason says it (PayoutWaitingReason in fiatless-v1.yaml): the
// backend reads it live from its fences, so a hold no lane wrote down, such as an outside payment, is named too.
const WAITING_REASONS: Record<string, { reason: string; why: string }> = {
  treasury_underfunded: {
    reason: TREASURY_WAIT,
    why: "The balance covers it, but the treasury cannot fund it yet. It goes out once the treasury holds enough.",
  },
  treasury_busy: {
    reason: "Waiting for the treasury's turn",
    why: "An EVM treasury sends one transaction at a time, and an earlier payout or a sweep's gas top-up goes first. It goes out once that one confirms.",
  },
  treasury_nonce_drift: {
    reason: "Waiting for the treasury's nonce",
    why: "The node reports a treasury transaction this gateway did not send. It goes out once that transaction is final, or once the node reports the treasury correctly again.",
  },
  network_unavailable: {
    reason: "Waiting for the network",
    why: "The network cannot be used now: its scanner is behind or stopped, its node did not answer, its fee is above the limit, a restored database waits for its recovery, or payout sends are on hold. It goes out once that ends.",
  },
  needs_operator: {
    reason: "Waiting for an operator",
    why: "A transaction sent outside Fiatless already paid this amount to this address, an earlier payout of this amount to this address failed but may still arrive, the payout failed the same way several times, its last send waits for a person, or its asset's payouts are turned off. An operator checks the chain, then says in Details whether a transaction paid it.",
  },
  retry_scheduled: {
    reason: "Trying again shortly",
    why: "An attempt ended without paying, and the next one starts shortly. Each attempt counts; when none is left, the payout fails.",
  },
};

export const PAYOUT_WAITING_REASONS = Object.keys(WAITING_REASONS);

const SETTLEMENT_REFUSED = {
  reason: WAITING_REASONS.needs_operator.reason,
  why: "Its transaction landed, but the chain does not show the full amount at the destination. Look on chain, then say in Details whether it paid.",
};

// Read live beside the payout (src/resources/withdrawals.ts): no lane sends anything while an operator holds every
// send.
const SENDS_HELD = {
  reason: "Sends are on hold",
  why: "An operator holds every payout send, for a backup or a drill. None goes out until they release them on the Payouts page.",
};

export function withdrawalView(record: Record<string, unknown>): WithdrawalView {
  const status = text(record?.status);
  const code = text(record?.failure_code);
  const known = STATUSES[status];
  const tone: ConsoleTone = known?.tone ?? "neutral";
  const failure = code ? FAILURES[code] : undefined;
  // A hash exists before any node accepts it; only confirming or confirmed prove inclusion.
  const hash = text(record?.tx_hash);
  const lastError = text(record?.last_error);
  // A claim keeps last_error, so past the queue a waiting code is stale and says nothing. A Tron or EVM treasury's
  // shortfall is read live, so it outranks a code its payout recorded earlier (src/resources/withdrawals.ts), and the
  // backend's own reason, where the page read one (_waiting_reason), outranks all.
  const answered = text(record?._waiting_reason);
  const waiting =
    record?._sends_held === true
      ? SENDS_HELD
      : Object.hasOwn(WAITING_REASONS, answered)
        ? WAITING_REASONS[answered]
        : record?._needs_operator === true && status === "queued"
          ? WAITING_REASONS.needs_operator
          : record?._treasury_short === true && status === "queued"
            ? WAITING.treasury_funds_insufficient
            : Object.hasOwn(WAITING, lastError)
              ? WAITING[lastError]
              : undefined;

  let chainProof = status === "failed" ? "No chain outcome recorded" : "";
  if (hash && status !== "confirmed" && status !== "confirming") {
    chainProof = "Hash recorded — verify on chain";
  } else if (failure) {
    chainProof = failure.chainProof ?? (failure.broadcast ? "May be on chain" : "Never broadcast");
  }

  let reason = failure?.reason ?? "";
  let why = failure?.why ?? "";
  let raw = "";
  if (hash && failure && !failure.broadcast) {
    reason = "Failure has a hash · verify chain outcome";
    why =
      "The record includes a transaction hash alongside a failure reported before payment. Check its chain outcome before taking further action.";
  }
  if (code && !failure) {
    reason = code;
    why = `No description for '${code}'.`;
  }
  if (status === "needs_approval") {
    const held = text(record?.approval_reason);
    reason = held ? `Waiting for approval: ${held}` : "Waiting for approval";
    why = held.startsWith(RESTORED) ? RESTORED_WHY : APPROVAL_WHY;
  } else if (!reason && waiting && status === "queued") {
    reason = waiting.reason;
    why = waiting.why;
  } else if (!reason && IN_FLIGHT.has(status) && lastError === "settlement_refused") {
    ({ reason, why } = SETTLEMENT_REFUSED);
  } else if (!reason && IN_FLIGHT.has(status) && record?._needs_operator === true) {
    ({ reason, why } = WAITING_REASONS.needs_operator);
    if (!waiting) raw = lastError;
  } else if (!reason && !waiting && IN_FLIGHT.has(status) && lastError) {
    reason = "An attempt recorded an error";
    why = nodeErrorWords(lastError) ?? "The network's node answered with an error.";
    raw = lastError;
  }

  return {
    label: known?.label ?? (status || "—"),
    tone,
    pill: TONES[tone].pill,
    dot: TONES[tone].dot,
    chainProof,
    reason,
    why,
    raw,
  };
}

export type PayoutStep = { label: string; state: "done" | "current" | "todo" | "stopped" };

const STEPS = ["Queued", "Signing", "Sent", "Confirming", "Confirmed"];
const REACHED: Record<string, number> = { queued: 0, signing: 1, broadcast: 2, confirming: 3, confirmed: 4 };

// Failed or unknown: the steps the record proves, then where it stopped.
export function payoutSteps(record: Record<string, unknown>): PayoutStep[] {
  const status = text(record?.status);
  // Before the queue: an operator's approval is the step it is at.
  if (status === "needs_approval") {
    return [{ label: "Approval", state: "current" }, ...STEPS.map((label) => ({ label, state: "todo" as const }))];
  }
  const reached = REACHED[status];
  if (reached !== undefined) {
    return STEPS.map((label, index) => ({
      label,
      state: index < reached || status === "confirmed" ? "done" : index === reached ? "current" : "todo",
    }));
  }
  const sent = Boolean(text(record?.broadcast_at) || text(record?.tx_hash));
  return [
    ...STEPS.slice(0, sent ? 3 : 1).map((label) => ({ label, state: "done" as const })),
    { label: withdrawalView(record).label, state: "stopped" },
  ];
}

/** The S status: a 16px icon and a word; amber when an in-flight payout waits or errs, with the one-line reason. */
export type PayoutMark = {
  word: string;
  tone: "good" | "warn" | "bad" | "ok";
  icon: "check" | "clock" | "warning" | "cross";
  reason: string;
};

export function payoutMark(record: Record<string, unknown>): PayoutMark {
  const view = withdrawalView(record);
  const status = text(record?.status);
  if (status === "confirmed") return { word: view.label, tone: "good", icon: "check", reason: "" };
  if (status === "failed") return { word: view.label, tone: "bad", icon: "cross", reason: view.reason };
  if (IN_FLIGHT.has(status) && view.reason)
    return { word: view.label, tone: "warn", icon: "warning", reason: view.reason };
  return { word: view.label, tone: "ok", icon: "clock", reason: view.reason };
}

/** The payout's steps as S dots: where it stopped is the step it is at. */
export function payoutDots(record: Record<string, unknown>): { label: string; state: "done" | "now" | "todo" }[] {
  return payoutSteps(record).map((step) => ({
    label: step.label,
    state: step.state === "done" || step.state === "todo" ? step.state : "now",
  }));
}

export function attemptsView(record: Record<string, unknown>): { text: string; exhausted: boolean } {
  const used = Number(record?.attempt_count ?? 0);
  const max = Number(record?.max_attempts ?? 0);
  if (!Number.isFinite(used) || !Number.isFinite(max) || max <= 0) {
    return { text: "—", exhausted: false };
  }
  return { text: `${used} / ${max}`, exhausted: used >= max };
}
