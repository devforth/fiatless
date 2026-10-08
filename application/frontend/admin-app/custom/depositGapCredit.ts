// The credit for a deposit no decoder understood: the dialog and the door run the same checks.
import { can } from "./can.js";
import type { DeploymentMode } from "./deploymentMode.js";
import { checkCountReason, typedBack } from "./treasuryCount.js";
import { errorMessageOf, isUuid, validateAmount, type Validation } from "./withdrawalForm.js";

export const DEPOSIT_GAP_CREDIT_DOOR = "custom:deposit_gaps.credit";

// The backend's rule; the hash is evidence only.
const TX_HASH = /^(0x)?[0-9A-Za-z]{32,128}$/;

// A ledger above the chain is an alarm, with no button.
export function offersDepositGapCredit(adminUser: unknown, row: Record<string, unknown> | null | undefined): boolean {
  return can(adminUser, DEPOSIT_GAP_CREDIT_DOOR) && row?.kind === "deposit_gap" && row?.status === "open" &&
    validateAmount(row?.delta).ok;
}

export type DepositGapCreditSubmission = { incident_id: string; expected_delta: string; reason: string; tx_hash: string };

// The trust boundary: on mainnet the operator must have typed the amount back.
export function parseDepositGapCredit(
  incidentId: unknown, body: unknown, mode: DeploymentMode,
): Validation<DepositGapCreditSubmission> {
  if (!isUuid(incidentId)) return { ok: false, error: "A deposit gap id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const delta = typeof input.expected_delta === "string" ? input.expected_delta.trim() : "";
  if (!validateAmount(delta).ok) return { ok: false, error: "The amount to credit must be a positive decimal" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const txHash = typeof input.tx_hash === "string" ? input.tx_hash.trim() : "";
  if (txHash !== "" && !TX_HASH.test(txHash)) return { ok: false, error: "That is not a transaction hash" };
  if (mode === "mainnet" && !typedBack(input.typed_amount, delta)) {
    return { ok: false, error: "Type the amount exactly as shown to credit it" };
  }
  return {
    ok: true,
    value: { incident_id: incidentId.toLowerCase(), expected_delta: delta, reason: reason.value, tx_hash: txHash },
  };
}

/** What the audit row records; the backend reads these back. Not "tx_hash": the trail redacts any key naming a hash. */
export function depositGapCreditAttestation(submission: DepositGapCreditSubmission) {
  return {
    expected_delta: submission.expected_delta,
    reason: submission.reason,
    transaction: submission.tx_hash === "" ? null : submission.tx_hash,
  };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toDepositGapCreditRequest(submission: DepositGapCreditSubmission, consoleAuditEventId: string) {
  return {
    expected_delta: submission.expected_delta,
    reason: submission.reason,
    ...(submission.tx_hash === "" ? {} : { tx_hash: submission.tx_hash }),
    console_audit_event_id: consoleAuditEventId,
  };
}

const REFUSALS: Record<string, string> = {
  gap_not_open: "Nothing was credited: the chain and the ledger agree again.",
  gap_changed: "Nothing was credited: the gap or the ledger changed since it was read, or is still changing. Review it after the next comparison.",
  ledger_above_chain: "Nothing was credited: the ledger counts more than the chain holds. That is an alarm, not a credit.",
  reading_orphaned: "Nothing was credited: the block the gap was read at left the chain. Wait for a new reading.",
  account_frozen: "Nothing was credited: a reorg froze this asset's ledger account. Resolve the reorg first.",
};

export function depositGapCreditRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
