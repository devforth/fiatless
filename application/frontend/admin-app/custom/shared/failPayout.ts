// The exit for a queued payout that can never be paid: the dialog and the door run the same checks.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const FAIL_PAYOUT_DOOR = "custom:withdrawals.fail";

// The backend's own bound (ops.PayoutOverdueAfter); the backend decides, this only offers the button.
export const PAYOUT_OVERDUE_MS = 60 * 60 * 1000;

// Offered beside a queued payout requested past the bound; a set-aside one is offered on Home.
export function offersFailPayout(row: Record<string, unknown>, now = Date.now()): boolean {
  const requested = typeof row.created_at === "string" ? Date.parse(row.created_at) : NaN;
  return row.status === "queued" && Number.isFinite(requested) && now - requested >= PAYOUT_OVERDUE_MS;
}

export type FailPayoutSubmission = { withdrawal_id: string; reason: string };

// The trust boundary: the backend's reason rule, and a payout id.
export function parseFailPayoutSubmission(withdrawalId: unknown, body: unknown): Validation<FailPayoutSubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return { ok: true, value: { withdrawal_id: withdrawalId.toLowerCase(), reason: reason.value } };
}

/** What the audit row records; the backend reads the reason back and must find it equal. */
export function failPayoutDecision(submission: FailPayoutSubmission) {
  return { reason: submission.reason };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toFailPayoutRequest(submission: FailPayoutSubmission, consoleAuditEventId: string) {
  return { ...failPayoutDecision(submission), console_audit_event_id: consoleAuditEventId };
}

const REFUSALS: Record<string, string> = {
  payout_not_queued: "Nothing changed: this payout no longer waits in the queue. Reload the page.",
  payout_still_in_its_lane:
    "Nothing changed: its lane may still pay it. This opens once the lane sets it aside or an hour after it was requested.",
  signed_send_may_land:
    "Nothing changed: a transaction this payout signed may still land. A Tron, Solana or XRPL one can be failed once it expires on the chain; a Bitcoin or EVM one stays with its own case.",
};

export function failPayoutRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
