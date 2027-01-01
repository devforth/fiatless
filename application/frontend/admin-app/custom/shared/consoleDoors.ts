// The doors that take a reason: clearing a network's halt, skipping what it cannot read, trying a failed history again,
// raising a deposit index, a token's deposits and payouts, holding payout sends, releasing a payout an outside transfer
// seemed to pay, the two ends of a stuck payout, and filling the empty nonce below one.
// The dialogs and the console's routes run the same checks as the backend; the backend decides.
import { RUNBOOK_BASE } from "./runbooks.js";
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, takesFeePolicy, type Validation } from "./withdrawalForm.js";

export const CLEAR_HALT_DOOR = "custom:scanners.clear_halt";
export const SKIP_UNREADABLE_DOOR = "custom:scanners.skip_unreadable";
/** The same trust as returning a set-aside item: work that gave up tries again. */
export const RETRY_HISTORY_DOOR = "custom:lane_items.return";
export const CAPABILITY_DOOR = "custom:blockchains.configure";
export const HOLD_SENDS_DOOR = "custom:payouts.hold";
export const RELEASE_PAYOUT_DOOR = "custom:payouts.release_repeated";
export const END_PAYOUT_DOOR = "custom:withdrawals.end";
/** For a viewer without END_PAYOUT_DOOR, wherever a text names what its buttons do. */
export const ASK_TO_END = `ask someone who may end a stuck payout (${END_PAYOUT_DOOR})`;

type Body = Record<string, unknown>;
const inputOf = (body: unknown) => (body && typeof body === "object" ? body : {}) as Body;

export type ReasonSubmission = { id: string; reason: string };

/** A door on one record that takes a reason alone: the record's id and the backend's reason rule. */
export function parseReasonSubmission(id: unknown, body: unknown, what: string): Validation<ReasonSubmission> {
  if (!isUuid(id)) return { ok: false, error: `A ${what} id is required` };
  const reason = checkCountReason(inputOf(body).reason);
  return reason.ok ? { ok: true, value: { id: id.toLowerCase(), reason: reason.value } } : reason;
}

/** A transaction a scanner waits on, as GET /admin/api/networks/status answers it. ours is true only on proof, and null
 * when the node's answer does not show for sure who sent it. */
export type UnreadableTransaction = { position: string; block: string; transaction: string; ours: boolean | null };

export const SKIP_NOTE =
  "Try another node first. Then open the transaction in an explorer and copy its id. If it paid one of your customers, the balance check usually finds the payment within a day (later on a small Tron plan): paste the id when you credit it from Deposit gaps. The check does not cover addresses used before Fiatless, closed addresses or coins you have not enabled: look for those in the explorer now.";

export const RETRY_NOTE =
  "Correct the cause first, or the history fails again. Deposits are credited all the while; sweeps wait until the history is complete.";

/** Why a history failed, as Retry shows it: the code the docs explain, and the backend's words. */
export const historyFacts = (code: unknown, message: unknown) => [
  { k: "Code", v: String(code ?? "—") },
  { k: "Why", v: String(message ?? "—") },
];

// Most networks spell a hash in hex, Solana in base58.
const CHAIN_HASH = /^[0-9A-Za-z]{32,88}$/;
const chainHash = (value: unknown) => (typeof value === "string" && CHAIN_HASH.test(value) ? value : null);

export type SkipSubmission = {
  network_id: string;
  block: string;
  transaction: string;
  nothing_left_own_addresses: true;
  reason: string;
};

export function parseSkipSubmission(networkId: unknown, body: unknown): Validation<SkipSubmission> {
  if (!isUuid(networkId)) return { ok: false, error: "A network id is required" };
  const input = inputOf(body);
  const block = chainHash(input.block);
  const transaction = chainHash(input.transaction);
  if (!block || !transaction) return { ok: false, error: "The transaction and its block are required" };
  if (input.nothing_left_own_addresses !== true) {
    return {
      ok: false,
      error: "Look the transaction up and confirm that the money did not leave any of your addresses",
    };
  }
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const network_id = networkId.toLowerCase();
  return {
    ok: true,
    value: { network_id, block, transaction, nothing_left_own_addresses: true, reason: reason.value },
  };
}

/** The next customer address is handed out above the index, on every network of the seed. */
export type RaiseIndexSubmission = { network_id: string; index: number; reason: string };

export function parseRaiseIndexSubmission(networkId: unknown, body: unknown): Validation<RaiseIndexSubmission> {
  if (!isUuid(networkId)) return { ok: false, error: "A network id is required" };
  const { index, reason: given } = inputOf(body);
  if (typeof index !== "number" || !Number.isInteger(index) || index < 1 || index > 2_147_483_647)
    return { ok: false, error: "Enter the index as a whole number, from 1 to 2147483647" };
  const reason = checkCountReason(given);
  return reason.ok ? { ok: true, value: { network_id: networkId.toLowerCase(), index, reason: reason.value } } : reason;
}

export type PaidBySubmission = { withdrawal_id: string; transaction: string; reason: string };

/** "This transaction paid it": the hash of the transaction that paid the payout. */
export function parsePaidBySubmission(withdrawalId: unknown, body: unknown): Validation<PaidBySubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = inputOf(body);
  const transaction = chainHash(typeof input.transaction === "string" ? input.transaction.trim() : null);
  if (!transaction) return { ok: false, error: "Paste the whole transaction hash" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return { ok: true, value: { withdrawal_id: withdrawalId.toLowerCase(), transaction, reason: reason.value } };
}

/** The transfers a person says paid something else; none unless each is a hash. */
export function parseNotPaidBy(value: unknown): Validation<string[]> {
  const hashes = value === undefined ? [] : Array.isArray(value) ? value.map(chainHash) : [null];
  return hashes.some((hash) => hash === null)
    ? { ok: false, error: "Name each transaction that paid something else by its hash" }
    : { ok: true, value: hashes as string[] };
}

export type FailPayoutSubmission = {
  withdrawal_id: string;
  checked_not_paid: true;
  not_paid_by: string[];
  reason: string;
};

/** "It was not paid": the person's word that they looked, and the transfers that paid something else. */
export function parseFailPayoutSubmission(withdrawalId: unknown, body: unknown): Validation<FailPayoutSubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = inputOf(body);
  if (input.checked_not_paid !== true)
    return { ok: false, error: "Check on chain that the treasury did not pay this payout" };
  const notPaidBy = parseNotPaidBy(input.not_paid_by);
  if (!notPaidBy.ok) return notPaidBy;
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const withdrawal_id = withdrawalId.toLowerCase();
  return {
    ok: true,
    value: { withdrawal_id, checked_not_paid: true, not_paid_by: notPaidBy.value, reason: reason.value },
  };
}

/** What holds an EVM payout at its nonce, as GET /admin/api/withdrawals/:id/shortfall answers it: the transaction that
 * waits (the payout's own, or for a queued one the one sent before it), and what the newest fill below it did. */
export type NonceGap = {
  withdrawal_id: string;
  kind: string;
  nonce: string;
  empty_nonce: string | null;
  treasury: string;
  fill_nonce: string | null;
  fill_status: string | null;
  fill_refusal_code: string | null;
};

/** What the fill asked for did, in a line; "" before one is asked. */
export function nonceFillText(gap: NonceGap): string {
  if (gap.fill_status === null) return "";
  if (gap.fill_refusal_code === "payment_at_nonce_reorged")
    return `Nonce ${gap.fill_nonce} is not filled: it is the nonce of a payment a reorg took. Follow the runbook (${RUNBOOK_BASE}/payouts#payoutoffchain).`;
  if (gap.fill_status !== "refused")
    return `Fiatless fills the treasury's empty nonce ${gap.fill_nonce}. The payout lands behind it.`;
  return gap.fill_refusal_code === "lower_nonce_empty"
    ? `Nonce ${gap.fill_nonce} was not filled: a lower nonce is empty too. Fill that one first.`
    : `Nonce ${gap.fill_nonce} was not filled: another transaction already took it.`;
}

/** A row of public.payout_held_by: a transfer that paid exactly this payout, or, with no chain_transaction_id, an
 * earlier payout's transaction that may still arrive. */
export type HeldBy = { incident_id: string | null; chain_transaction_id: string | null; tx_hash: string };

/** What an earlier payout that may still arrive means for this one: whether it alone keeps this one queued (waits),
 * and, for whoever may end a payout (mayEnd), what stops it. */
export function earlierPayoutText(chainCode: unknown, waits: boolean, gap: NonceGap | null, mayEnd: boolean): string {
  const said = ["If both arrived, the customer would be paid twice."];
  if (waits)
    said.push(
      "Once the earlier one can no longer arrive, this one goes out by itself, or fails if its attempts are spent, or this page offers “Send anyway”.",
    );
  const paidByHand = `If it is confirmed, do not: its payment could be lost (${RUNBOOK_BASE}/payouts#payoutoffchain).`;
  const offChain = `If it is confirmed, follow the runbook (${RUNBOOK_BASE}/payouts#payoutoffchain).`;
  // takesFeePolicy: EVM alone does.
  if (mayEnd && gap?.empty_nonce)
    said.push("If the earlier one failed, press “Fill empty nonce” to stop it.", offChain);
  else if (mayEnd && waits && takesFeePolicy(chainCode) && !gap?.fill_status)
    said.push(
      "If the earlier one failed, press “Fill empty nonce” to stop it: it shows here once a later payout is sent. If there is none, first make a small payout to a wallet of your own. If you have filled it already, wait: on Ethereum it takes about 26 minutes.",
      offChain,
    );
  else if (mayEnd && waits && chainCode === "bitcoin")
    said.push(
      `On Bitcoin that may never happen. If the earlier one failed, wait, or pay by hand, but only with its coin (${RUNBOOK_BASE}/payouts#repeat-waits-bitcoin).`,
      paidByHand,
    );
  return said.join(" ");
}

export type FillNonceSubmission = { withdrawal_id: string; nonce: string; reason: string };

/** "Fill empty nonce": the treasury's nonce that nothing took. */
export function parseFillNonceSubmission(withdrawalId: unknown, body: unknown): Validation<FillNonceSubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = inputOf(body);
  const nonce = typeof input.nonce === "string" ? input.nonce.trim() : "";
  if (!/^(0|[1-9][0-9]{0,18})$/.test(nonce)) return { ok: false, error: "The nonce is a whole number" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return { ok: true, value: { withdrawal_id: withdrawalId.toLowerCase(), nonce, reason: reason.value } };
}

export type CapabilitySubmission = {
  asset_id: string;
  capability: "deposit" | "payout";
  enabled: boolean;
  reason: string;
};

export function parseCapabilitySubmission(assetId: unknown, body: unknown): Validation<CapabilitySubmission> {
  if (!isUuid(assetId)) return { ok: false, error: "An asset id is required" };
  const input = inputOf(body);
  if (input.capability !== "deposit" && input.capability !== "payout")
    return { ok: false, error: "Choose deposits or payouts" };
  if (typeof input.enabled !== "boolean") return { ok: false, error: "Say whether to turn it on or off" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return {
    ok: true,
    value: {
      asset_id: assetId.toLowerCase(),
      capability: input.capability,
      enabled: input.enabled,
      reason: reason.value,
    },
  };
}

export const capabilityDecision = (submission: CapabilitySubmission) => ({
  capability: submission.capability,
  enabled: submission.enabled,
  reason: submission.reason,
});

export type SendsSubmission = { held: boolean; reason: string };

export function parseSendsSubmission(body: unknown): Validation<SendsSubmission> {
  const input = inputOf(body);
  if (typeof input.held !== "boolean") return { ok: false, error: "Say whether to hold or release sends" };
  const reason = checkCountReason(input.reason);
  return reason.ok ? { ok: true, value: { held: input.held, reason: reason.value } } : reason;
}

export const sendsDecision = (submission: SendsSubmission) => ({ held: submission.held, reason: submission.reason });

/** Exactly the backend's request: what the audit row recorded and the row's id, nothing the browser sent besides. */
export const doorRequest = (decision: Body, consoleAuditEventId: string) => ({
  ...decision,
  console_audit_event_id: consoleAuditEventId,
});

/** The hold on payout sends, as GET /admin/api/payout-sends answers it. */
export type PayoutSends = {
  held: boolean;
  reason: string | null;
  by: string | null;
  at: string | null;
  queued: number;
  signing: number;
};

const REFUSALS: Record<string, string> = {
  network_not_halted: "Nothing changed: the network's scanner is not halted. Reload the page.",
  scanner_lease_held: "Nothing changed: a scanner still holds the network. Try again in a minute.",
  already_skipped: "Nothing changed: someone has already skipped this transaction. Reload the page.",
  not_waiting: "Nothing changed: the scanner no longer waits on this transaction. Reload the page.",
  transaction_is_ours:
    "Nothing changed: one of your own addresses made this transaction, so skipping it could pay twice. Use another node, or wait for a release that reads it.",
  history_not_failed:
    "Nothing changed: this history has not failed, or someone has already retried it. Reload the page.",
  address_used_before:
    "Nothing changed: this address was used before Fiatless, so no retry can prove its history. Give the customer a new address.",
  network_hands_out_no_addresses: "Nothing changed: this network hands out no customer addresses.",
  asset_not_active: "Nothing changed: the asset is not enabled yet. Enable it first.",
  native_asset:
    "Nothing changed: the network's own coin pays every fee there, so it always takes deposits and pays out. Hold sends stops every payout.",
  capability_unchanged: "Nothing changed: it was already so. Reload the page.",
  payout_signing: "Nothing changed: a payout of it is being signed. Try again once it is sent.",
  payout_sends_already_held: "Nothing changed: sends are already held. Reload the page.",
  payout_sends_not_held: "Nothing changed: sends are not held. Reload the page.",
  payout_not_held_by_an_outflow:
    "Nothing changed: no outside transfer holds this payout. Reload the page to see why it waits.",
  earlier_payout_may_land:
    "Nothing changed: an earlier payout of the same amount to this address may still arrive, and then the customer would be paid twice. Once that one can no longer arrive, this one goes out by itself, or fails if its attempts are spent, or its page offers Send anyway.",
};

/** A door's refusal in words, its own by code or by the request field it names; any other answer as the backend or the
 * route said it. */
export function doorRefusal(status: number, body: unknown, own: Record<string, string> = {}): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (error !== null && typeof error === "object") {
    const { code, field } = error as { code?: unknown; field?: unknown };
    for (const key of [code, field]) if (typeof key === "string" && Object.hasOwn(own, key)) return own[key];
    if (status === 409 && typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}

export const DOOR_REFUSAL_CODES = Object.keys(REFUSALS);
