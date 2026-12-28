// Confirmed payments that wait at the customer's address for the shop's answer (HOLD_PAYMENTS): the list in words, and
// an operator's answer for the shop. The dialogs and the console's doors run the same checks.
import { shortAddress } from "./addressDisplay.js";
import { agoText } from "./homeBalances.js";
import { formatConsoleUtc } from "./consoleDate.js";
import { networkTitle } from "./chainHue.js";
import { checkCountReason } from "./treasuryCount.js";
import { isUuid, validateAddress, validateTag, type Validation } from "./withdrawalForm.js";

export const HELD_PAGE = 10;

/** The filter's tabs, by the statuses each lists. */
export const HELD_FILTERS = [
  { id: "all", label: "All", statuses: ["waiting", "needs_approval", "sending", "returned", "released"] },
  { id: "waiting", label: "Waiting", statuses: ["waiting"] },
  { id: "needs_approval", label: "To approve", statuses: ["needs_approval"] },
  { id: "sending", label: "Sending", statuses: ["sending"] },
  { id: "returned", label: "Returned", statuses: ["returned"] },
  { id: "released", label: "Released", statuses: ["released"] },
];

export type HeldPayment = {
  id: string;
  status: string;
  /** Why it waits again (a code), or the payout limit it would pass (words). */
  reason: string | null;
  /** A recovery asked about it on its way: the lost database may have sent it, whatever happened since. */
  restored: boolean;
  amount: string;
  symbol: string;
  /** The network's own coin, which pays the network fee of its own transfer. */
  native: boolean;
  customer: string;
  network: string;
  network_kind: string;
  chain: string;
  at: string;
  /** False once a reorg took the payment: no answer is taken then. */
  confirmed: boolean;
  tx_hash: string;
  tx_url: string | null;
  /** Null while nobody named one, or for a role that may not read destinations. */
  destination: { address: string; tag: number | null } | null;
};
export type HeldPage = { rows: HeldPayment[]; next: string | null };

const REASONS: Record<string, string> = {
  money_already_left: "Money left the address",
  payment_brought_less: "It came back smaller",
  amount_below_fee: "Not worth its network fee",
  node_refuses_the_transfer: "The address refused it",
  token_refused: "The token refused it",
  destination_token_account_unusable: "The address cannot take this token",
  destination_tag_required: "The address needs a tag",
  destination_refuses_the_sender: "The address refuses this sender",
  destination_account_below_reserve: "Too small to open the account",
  coins_not_available: "Its coins cannot be spent now",
  coins_spent_elsewhere: "Its coins were spent elsewhere",
  protocol_execution_failed: "The transfer failed on chain",
  restored: "A backup was restored",
};
export const HELD_REASON_CODES = Object.keys(REASONS);

const OWN_RECORD =
  "The merchant is told, and its own record of the payment decides about the credit. This cannot be taken back.";

/** What a release does. The merchant hears the first two cases too; the release itself can still find that money left. */
export const releaseNote = ({ reason, restored }: Pick<HeldPayment, "reason" | "restored">) =>
  reason === "money_already_left"
    ? `Money has already left the customer's address, this payment's or another one's. ${OWN_RECORD}`
    : restored
      ? `The money may have left before the backup was restored: look on the chain first. ${OWN_RECORD}`
      : "The merchant is told, and the next sweep takes what is still at the customer's address to the treasury. This cannot be taken back.";

/** What a send takes out of the amount: the install pays it for a token, and on Solana for SOL too. */
export const sendLess = ({ native, chain }: Pick<HeldPayment, "native" | "chain">) =>
  !native || chain === "solana"
    ? ""
    : chain === "xrpl"
      ? ", less the network fee and any reserve the account must keep"
      : ", less the network fee";

/** What the backend may refuse here, by its code or the field it names: its own words are for a shop's developer. */
export const HELD_REFUSALS: Record<string, string> = {
  resource_conflict: "Nothing changed: someone has already answered this payment. Reload the page.",
  payment_not_confirmed:
    "Nothing changed: a chain reorganisation took this payment. It can be answered once it confirms again.",
  destination_not_allowed:
    "Nothing changed: this address belongs to Fiatless, a customer's or the treasury's. Enter another one.",
  asset_unavailable:
    "Nothing changed: payouts of this coin are off, or this install does not run the network. See Details on the network's page.",
  service_unavailable:
    "Nothing changed: a restored database waits for its recovery. Finish the recovery, then answer again.",
  "destination.address": "Nothing changed: this address cannot take this coin on this network. Check every character.",
  "destination.tag": "Nothing changed: addresses on this network have no destination tag.",
};

type Mark = { word: string; tone: "good" | "warn" | "ok"; icon: "check" | "clock" | "warning" };
const MARKS: Record<string, Mark> = {
  waiting: { word: "Waiting", tone: "warn", icon: "warning" },
  needs_approval: { word: "To approve", tone: "warn", icon: "warning" },
  sending: { word: "Sending", tone: "ok", icon: "clock" },
  returned: { word: "Returned", tone: "good", icon: "check" },
  released: { word: "Released", tone: "good", icon: "check" },
};

export function heldRow(payment: HeldPayment, now: number) {
  const open = payment.status === "waiting" || payment.status === "needs_approval";
  const sentTo = payment.destination?.address;
  return {
    ...payment,
    ...(MARKS[payment.status] ?? { word: payment.status, tone: "ok" as const, icon: "clock" as const }),
    network: networkTitle(payment.network, payment.network_kind),
    why:
      open && !payment.confirmed
        ? "Off the chain for now"
        : (REASONS[payment.reason ?? ""] ?? payment.reason ?? (sentTo ? `To ${shortAddress(sentTo)}` : "")),
    ago: agoText(payment.at, now),
    at: formatConsoleUtc(payment.at),
    answerable: open && payment.confirmed,
  };
}

/** status, and for a payment to approve the destination: what the person saw, which the backend compares. */
export type HeldAnswer = {
  id: string;
  status: "waiting" | "needs_approval";
  reason: string;
  destination: { address: string; tag: number | null } | null;
};

export function parseHeldAnswer(id: unknown, send: boolean, body: unknown): Validation<HeldAnswer> {
  if (!isUuid(id)) return { ok: false, error: "A held payment id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const { status } = input;
  if (status !== "waiting" && status !== "needs_approval") {
    return { ok: false, error: "The payment no longer waits for an answer. Reload the page." };
  }
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  const answer = { id: id.toLowerCase(), status, reason: reason.value } as const;
  if (!send) return { ok: true, value: { ...answer, destination: null } };
  const address = validateAddress(input.address);
  if (!address.ok) return address;
  const tag = validateTag(input.tag);
  return tag.ok ? { ok: true, value: { ...answer, destination: { address: address.value, tag: tag.value } } } : tag;
}

/** What the audit row records: the backend reads it back and must find every value equal. */
export function heldAnswerAudit({ status, reason, destination }: HeldAnswer) {
  return destination ? { status, reason, ...destination } : { status, reason };
}

/** Exactly the backend's request. */
export function toHeldAnswerRequest({ status, reason, destination }: HeldAnswer, consoleAuditEventId: string) {
  return {
    decision: destination ? "send" : "release",
    ...(destination ? { destination } : {}),
    status,
    reason,
    console_audit_event_id: consoleAuditEventId,
  };
}
