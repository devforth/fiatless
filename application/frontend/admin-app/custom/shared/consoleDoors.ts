// The doors that replaced CLI commands: clearing a network's halt, skipping what it cannot read, resolving a payout's
// case, a token's deposits and payouts, holding payout sends, and releasing a payout an outside transfer seemed to pay.
// The dialogs and the console's routes run the same checks as the backend; the backend decides.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const CLEAR_HALT_DOOR = "custom:scanners.clear_halt";
export const SKIP_UNREADABLE_DOOR = "custom:scanners.skip_unreadable";
export const RESOLVE_CASE_DOOR = "custom:cases.resolve";
export const CAPABILITY_DOOR = "custom:blockchains.configure";
export const HOLD_SENDS_DOOR = "custom:payouts.hold";
export const RELEASE_PAYOUT_DOOR = "custom:payouts.release_repeated";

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

// Tron spells a hash in hex, Solana in base58.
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

// What a case's resolution says, in the operator's words, and the code the backend keeps.
export const CASE_OUTCOMES = [
  {
    outcome: "resolved",
    code: "confirmed_on_chain",
    label: "It is on chain",
    hint: "The payout's transaction is in a block: its lane settles it from the chain.",
  },
  {
    outcome: "cancelled",
    code: "not_on_chain",
    label: "It will not land",
    hint: "No transaction of it can land any more. The case closes; it moves no money and releases no hold.",
  },
] as const;
export type CaseOutcome = (typeof CASE_OUTCOMES)[number]["outcome"];

export type CaseSubmission = { case_id: string; outcome: CaseOutcome; code: string; reason: string };

export function parseCaseSubmission(caseId: unknown, body: unknown): Validation<CaseSubmission> {
  if (!isUuid(caseId)) return { ok: false, error: "A case id is required" };
  const input = inputOf(body);
  const chosen = CASE_OUTCOMES.find((entry) => entry.outcome === input.outcome);
  if (!chosen) return { ok: false, error: "Choose what the chain shows" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return {
    ok: true,
    value: { case_id: caseId.toLowerCase(), outcome: chosen.outcome, code: chosen.code, reason: reason.value },
  };
}

export const caseDecision = (submission: CaseSubmission) => ({
  outcome: submission.outcome,
  code: submission.code,
  reason: submission.reason,
});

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
  case_not_awaiting_operator: "Nothing changed: automation still owns this case. Reload the page.",
  case_resolved_differently:
    "Nothing changed: the case was already closed another way. The audit log names who closed it.",
  asset_not_active: "Nothing changed: the asset is not enabled yet. Enable it first.",
  native_asset:
    "Nothing changed: the network's own coin pays every fee there, so it always takes deposits and pays out. Hold sends stops every payout.",
  capability_unchanged: "Nothing changed: it was already so. Reload the page.",
  payout_signing: "Nothing changed: a payout of it is being signed. Try again once it is sent.",
  payout_sends_already_held: "Nothing changed: sends are already held. Reload the page.",
  payout_sends_not_held: "Nothing changed: sends are not held. Reload the page.",
  payout_not_held_by_an_outflow:
    "Nothing changed: no outside transfer holds this payout. Reload the page to see why it waits.",
};

/** A door's refusal in words; any other answer as the backend or the route said it. */
export function doorRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}

export const DOOR_REFUSAL_CODES = Object.keys(REFUSALS);
