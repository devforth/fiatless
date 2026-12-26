// The install's payout approval: its mode and limits, and approving or rejecting a payout that waits. The dialogs and
// the console's doors run the same checks as the backend.
import { parseNotPaidBy } from "./consoleDoors.js";
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const APPROVE_PAYOUT_DOOR = "custom:withdrawals.approve";
export const PAYOUT_LIMITS_DOOR = "custom:payout_limits.configure";
export const PAYOUT_APPROVAL_PAGE = "/payout-approval";

export type ApprovalMode = "off" | "auto" | "manual";

export const APPROVAL_MODES: readonly { value: ApprovalMode; label: string; hint: string }[] = [
  {
    value: "auto",
    label: "Auto within limits",
    hint: "A payout over a limit, or to a new address past its budget, waits for approval. USDT and USDC count as 1 USD. Another coin's payout also waits when its USD price is missing, newly sourced or 25% below its recent payouts.",
  },
  { value: "manual", label: "All manual", hint: "Every payout waits for approval." },
  { value: "off", label: "Off", hint: "Every payout goes out at once; the limits only feed the alerts." },
];

/** The backend's getPayoutApproval, in the console's words. */
export type ApprovalSettings = {
  mode: ApprovalMode;
  destination_24h_usd: string;
  install_hour_usd: string;
  install_day_usd: string;
  install_hour_payouts: number;
  install_day_payouts: number;
  new_destinations_24h_usd: string;
  known_after_days: number;
  defaults: boolean;
  rates_enabled: boolean;
  by: string | null;
  at: string | null;
};

export type ApprovalSettingsSubmission = Pick<
  ApprovalSettings,
  | "mode"
  | "destination_24h_usd"
  | "install_hour_usd"
  | "install_day_usd"
  | "install_hour_payouts"
  | "install_day_payouts"
  | "new_destinations_24h_usd"
  | "known_after_days"
> & { reason: string };

// SetPayoutApprovalRequest's pattern: dollars and cents below 10^15, above zero.
const USD = /^(?:0|[1-9][0-9]{0,14})(?:\.[0-9]{1,2})?$/;
const COUNT_LIMIT = 1_000_000_000;
const DAYS_LIMIT = 365;

export const LIMIT_FIELDS = [
  { name: "install_hour_usd", label: "USD an hour", kind: "usd" },
  { name: "install_day_usd", label: "USD in 24 hours", kind: "usd" },
  { name: "destination_24h_usd", label: "USD to one address in 24 hours", kind: "usd" },
  { name: "install_hour_payouts", label: "Payouts an hour", kind: "count" },
  { name: "install_day_payouts", label: "Payouts in 24 hours", kind: "count" },
  { name: "new_destinations_24h_usd", label: "USD to new addresses in 24 hours", kind: "usd" },
  { name: "known_after_days", label: "Days after a confirmed payout until an address is known", kind: "days" },
] as const;

/** One limit as typed: a USD amount, a count or a number of days; "" when it is fine. */
export function limitError(kind: "usd" | "count" | "days", value: unknown): string {
  if (kind === "usd") {
    const text = typeof value === "string" ? value.trim() : typeof value === "number" ? String(value) : "";
    return USD.test(text) && Number(text) > 0 ? "" : "Dollars above 0, with cents at most";
  }
  const count =
    typeof value === "number" ? value : typeof value === "string" && /^\d+$/.test(value.trim()) ? Number(value) : NaN;
  if (kind === "days") return Number.isInteger(count) && count >= 1 && count <= DAYS_LIMIT ? "" : "Days from 1 to 365";
  return Number.isInteger(count) && count >= 1 && count <= COUNT_LIMIT ? "" : "A whole number from 1";
}

// The trust boundary: the backend's own rules, and nothing else rides along.
export function parseApprovalSettings(body: unknown): Validation<ApprovalSettingsSubmission> {
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const mode = input.mode;
  if (!APPROVAL_MODES.some((option) => option.value === mode)) return { ok: false, error: "Pick a mode" };
  for (const field of LIMIT_FIELDS) {
    const error = limitError(field.kind, input[field.name]);
    if (error) return { ok: false, error: `${field.label}: ${error}` };
  }
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const usd = (name: string) => String(input[name]).trim();
  const count = (name: string) => Number(input[name]);
  return {
    ok: true,
    value: {
      mode: mode as ApprovalMode,
      destination_24h_usd: usd("destination_24h_usd"),
      install_hour_usd: usd("install_hour_usd"),
      install_day_usd: usd("install_day_usd"),
      install_hour_payouts: count("install_hour_payouts"),
      install_day_payouts: count("install_day_payouts"),
      new_destinations_24h_usd: usd("new_destinations_24h_usd"),
      known_after_days: count("known_after_days"),
      reason: reason.value,
    },
  };
}

/** What the audit row records: the backend reads it back and must find every value equal. */
export function approvalSettingsDecision(submission: ApprovalSettingsSubmission) {
  return { ...submission };
}

/** Exactly the backend's request. */
export function toApprovalSettingsRequest(submission: ApprovalSettingsSubmission, consoleAuditEventId: string) {
  return { ...approvalSettingsDecision(submission), console_audit_event_id: consoleAuditEventId };
}

/** not_paid_by: a rejection's alone, the transfers that look like the payout and paid something else. */
export type PayoutDecisionSubmission = {
  withdrawal_id: string;
  approve: boolean;
  reason: string;
  not_paid_by?: string[];
};

export function parsePayoutDecision(
  withdrawalId: unknown,
  approve: boolean,
  body: unknown,
): Validation<PayoutDecisionSubmission> {
  if (!isUuid(withdrawalId)) return { ok: false, error: "A payout id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const decision = { withdrawal_id: withdrawalId.toLowerCase(), approve, reason: reason.value };
  if (approve) return { ok: true, value: decision };
  const notPaidBy = parseNotPaidBy(input.not_paid_by);
  return notPaidBy.ok ? { ok: true, value: { ...decision, not_paid_by: notPaidBy.value } } : notPaidBy;
}

export function payoutDecisionAudit(submission: PayoutDecisionSubmission) {
  const { reason, not_paid_by } = submission;
  return submission.approve ? { reason } : { reason, not_paid_by: not_paid_by ?? [] };
}

export function toPayoutDecisionRequest(submission: PayoutDecisionSubmission, consoleAuditEventId: string) {
  return { ...payoutDecisionAudit(submission), console_audit_event_id: consoleAuditEventId };
}

const REFUSALS: Record<string, string> = {
  payout_not_awaiting_approval: "Nothing changed: this payout no longer waits for approval. Reload the page.",
  recovery_open:
    "Nothing changed: a restored database's recovery is open. Decide the payout once an operator accepts it.",
};

export function payoutDecisionRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}

const dollars = (value: string) => {
  const [whole, cents] = value.split(".");
  return `${whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",")}${cents ? `.${cents.padEnd(2, "0")}` : ""}`;
};

/** The limits in one line: "10,000 USD an hour, 25,000 USD in 24 hours, 5,000 USD to one address in 24 hours". */
export function limitsText(settings: ApprovalSettings): string {
  return (
    `${dollars(settings.install_hour_usd)} USD an hour, ${dollars(settings.install_day_usd)} USD in 24 hours, ` +
    `${dollars(settings.destination_24h_usd)} USD to one address in 24 hours`
  );
}

export function modeLabel(mode: unknown): string {
  return APPROVAL_MODES.find((option) => option.value === mode)?.label ?? String(mode ?? "");
}

/** Home's quiet line, before its Review link: what holds payouts, or the shipped limits nobody has reviewed. */
export function approvalHomeLine(settings: ApprovalSettings | null): string {
  if (!settings) return "";
  if (settings.mode === "auto" && !settings.rates_enabled) {
    return "Prices are off: payouts wait for approval, except USDT and USDC.";
  }
  if (!settings.defaults) return "";
  return `Payout limits: defaults (${modeLabel(settings.mode)}; ${limitsText(settings)}).`;
}

export function approvalSettingsOf(body: unknown): ApprovalSettings | null {
  const read = (body ?? {}) as Record<string, unknown>;
  if (!APPROVAL_MODES.some((option) => option.value === read.mode)) return null;
  return {
    mode: read.mode as ApprovalMode,
    destination_24h_usd: String(read.destination_24h_usd ?? ""),
    install_hour_usd: String(read.install_hour_usd ?? ""),
    install_day_usd: String(read.install_day_usd ?? ""),
    install_hour_payouts: Number(read.install_hour_payouts),
    install_day_payouts: Number(read.install_day_payouts),
    new_destinations_24h_usd: String(read.new_destinations_24h_usd ?? ""),
    known_after_days: Number(read.known_after_days),
    defaults: read.defaults === true,
    rates_enabled: read.rates_enabled === true,
    by: typeof read.by === "string" ? read.by : null,
    at: typeof read.at === "string" ? read.at : null,
  };
}
