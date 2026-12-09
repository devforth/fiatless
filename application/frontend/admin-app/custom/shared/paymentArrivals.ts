// What one payment left at customer addresses, decided at once: the panel and the door run the same checks.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, validateAmount, type Validation } from "./withdrawalForm.js";

export const PAYMENT_ARRIVALS_DOOR = "custom:unrequested_arrivals.decide";

// The backend's review digest: 16 lowercase hex characters.
const REVIEW = /^[0-9a-f]{16}$/;

// One asset of the review, as the backend sends it.
export type PaymentArrivals = {
  chain_asset_id: string;
  symbol: string;
  incidents: number;
  amount: string;
  review: string;
  shared: number;
  shared_amount: string;
};

// Only well-formed rows reach the panel; null when the backend sent something else.
export function arrivalsOf(body: unknown): PaymentArrivals[] | null {
  const rows = (body as { arrivals?: unknown } | null)?.arrivals;
  if (!Array.isArray(rows)) return null;
  const arrivals: PaymentArrivals[] = [];
  for (const row of rows) {
    if (
      !row ||
      typeof row !== "object" ||
      !isUuid(row.chain_asset_id) ||
      typeof row.symbol !== "string" ||
      !Number.isSafeInteger(row.incidents) ||
      row.incidents < 1 ||
      !validateAmount(row.amount).ok ||
      typeof row.review !== "string" ||
      !REVIEW.test(row.review) ||
      !Number.isSafeInteger(row.shared) ||
      row.shared < 0 ||
      typeof row.shared_amount !== "string"
    )
      return null;
    arrivals.push({
      chain_asset_id: row.chain_asset_id,
      symbol: row.symbol,
      incidents: row.incidents,
      amount: row.amount,
      review: row.review,
      shared: row.shared,
      shared_amount: row.shared_amount,
    });
  }
  return arrivals;
}

export type PaymentArrivalsDecision = {
  transaction_id: string;
  chain_asset_id: string;
  decision: "accept" | "dismiss";
  incidents: number;
  amount: string;
  review: string;
  reason: string;
};

// The trust boundary: what the review showed, a decision, and the backend's reason rule.
export function parsePaymentArrivalsDecision(
  transactionId: unknown,
  body: unknown,
): Validation<PaymentArrivalsDecision> {
  if (!isUuid(transactionId)) return { ok: false, error: "A transaction id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  if (!isUuid(input.chain_asset_id)) return { ok: false, error: "An asset id is required" };
  if (input.decision !== "accept" && input.decision !== "dismiss") return { ok: false, error: "Accept or dismiss" };
  const incidents = input.incidents;
  if (typeof incidents !== "number" || !Number.isSafeInteger(incidents) || incidents < 1) {
    return { ok: false, error: "The incidents must be the count the review showed" };
  }
  if (typeof input.amount !== "string" || !validateAmount(input.amount).ok) {
    return { ok: false, error: "The amount must be the positive decimal the review showed" };
  }
  if (typeof input.review !== "string" || !REVIEW.test(input.review)) {
    return { ok: false, error: "The review must be the 16 hex characters the review showed" };
  }
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return {
    ok: true,
    value: {
      transaction_id: transactionId.toLowerCase(),
      chain_asset_id: input.chain_asset_id.toLowerCase(),
      decision: input.decision,
      incidents,
      amount: input.amount,
      review: input.review,
      reason: reason.value,
    },
  };
}

/** What the audit row records; the backend reads every field back and must find it equal. */
export function paymentArrivalsAttestation(decision: PaymentArrivalsDecision) {
  return {
    chain_asset_id: decision.chain_asset_id,
    decision: decision.decision,
    incidents: decision.incidents,
    amount: decision.amount,
    review: decision.review,
    reason: decision.reason,
  };
}

/** Exactly the backend's request: nothing the browser sent rides along. The audit row names the asset as it did. */
export function toPaymentArrivalsRequest(decision: PaymentArrivalsDecision, consoleAuditEventId: string) {
  const { chain_asset_id: asset_id, ...decided } = paymentArrivalsAttestation(decision);
  return { asset_id, ...decided, console_audit_event_id: consoleAuditEventId };
}

// The backend's refusal names the customer and the figures; it is shown as it came.
export function paymentArrivalsRefusal(status: number, body: unknown): string {
  const message = ((body as { error?: unknown } | null)?.error as { message?: unknown } | null)?.message;
  if (status === 409 && typeof message === "string" && message !== "") return `Nothing was decided: ${message}`;
  return errorMessageOf(body, status);
}
