// The exit for an EVM payout whose nonce another transaction took: the dialog and the door run the same checks.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const CONSUMED_NONCE_DOOR = "custom:withdrawals.fail_consumed_nonce";

// Flagged while broadcast, or escalated while its nonce had moved on; the backend still demands the proof.
export function offersConsumedNonceExit(row: Record<string, unknown>): boolean {
  return (
    row.status === "operator_attention" &&
    (row.reason_code === "nonce_consumed_elsewhere" ||
      row.attention_reason_code === "nonce_consumed_elsewhere" ||
      row.last_safe_error_code === "reconciliation_nonce_advanced")
  );
}

export type ConsumedNonceSubmission = { withdrawal_id: string; reason: string };

// The trust boundary: the backend's reason rule, and the attestation only as a literal true.
export function parseConsumedNonceSubmission(
  withdrawalId: unknown,
  body: unknown,
): Validation<ConsumedNonceSubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  if (input.consumer_is_not_this_payout !== true) {
    return { ok: false, error: "Confirm that the transaction that took the nonce did not pay this payout" };
  }
  return { ok: true, value: { withdrawal_id: withdrawalId.toLowerCase(), reason: reason.value } };
}

/** What the audit row records; the backend reads these two fields back and must find them equal. */
export function consumedNonceAttestation(submission: ConsumedNonceSubmission) {
  return { reason: submission.reason, consumer_is_not_this_payout: true };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toConsumedNonceRequest(submission: ConsumedNonceSubmission, consoleAuditEventId: string) {
  return { ...consumedNonceAttestation(submission), console_audit_event_id: consoleAuditEventId };
}

const REFUSALS: Record<string, string> = {
  nonce_not_proven_consumed:
    "Nothing changed: no confirmed block proves yet that another transaction took this payout's nonce. Try again once it confirms.",
  payout_not_awaiting_its_nonce: "Nothing changed: this payout no longer waits on its nonce. Reload the page.",
  reconciliation_in_flight: "Nothing changed: a reconciliation of this payout is running. Try again in a minute.",
};

export function consumedNonceRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
