// Ownership is resolved server-side (wallet_transactions list hook), so the browser never gets every address we own.

import { isNonZeroExactDecimal, isPositiveExactDecimal } from "./exactDecimal.js";

export const ADDRESS_ANNOTATIONS: Record<string, string> = {
  sender_address: "_sender_wallet_id",
  recipient_address: "_recipient_wallet_id",
};

export const ADDRESSES_UNRESOLVED = "_addresses_unresolved";

// A movement's own wallet address (wallet_transactions' show hook), under field:wallets.address only.
export const OWN_WALLET_ANNOTATION = "_wallet_address";

// Whether the transaction took a held payment to the address named for it: that address is nobody's here.
export const HELD_PAYMENT_ANNOTATION = "_held_payment";

// From chains.logo_url, the family's logo.
export const CHAIN_LOGO_ANNOTATION = "_chain_logo_url";

export const EXPLORER_TX_ANNOTATION = "_explorer_tx_url";

// AdminForth rewrites foreignResource columns to { label, pk } before afterDatasourceResponse, but only on some paths.
export function foreignKeyOf(record: Record<string, unknown> | null | undefined, field: string): string | null {
  const value = record?.[field];
  if (typeof value === "string") return value.length > 0 ? value : null;
  if (value && typeof value === "object") {
    const pk = (value as { pk?: unknown }).pk;
    if (typeof pk === "string" && pk.length > 0) return pk;
  }
  return null;
}

export type AddressKind = "ours" | "external" | "unknown";

export type AddressIdentity = {
  full: string;
  short: string;
  kind: AddressKind;
  walletId: string | null;
};

const HEAD = 6;
const TAIL = 4;

// Head and tail: our own addresses share prefixes on several chains, so a prefix alone is ambiguous.
export function shortAddress(value: unknown): string {
  const address = typeof value === "string" ? value : "";
  if (address.length <= HEAD + TAIL + 1) return address;
  return `${address.slice(0, HEAD)}…${address.slice(-TAIL)}`;
}

// "unknown" when unresolved: calling one of our wallets external would make a sweep look like a payout.
export function addressIdentity(record: Record<string, unknown> | null | undefined, field: string): AddressIdentity {
  const raw = record?.[field];
  const full = typeof raw === "string" ? raw : "";
  const base = { full, short: shortAddress(full) };
  if (full.length === 0) {
    return { ...base, kind: "unknown", walletId: null };
  }
  if (record?.[ADDRESSES_UNRESOLVED] === true) {
    return { ...base, kind: "unknown", walletId: null };
  }
  const annotation = ADDRESS_ANNOTATIONS[field];
  const walletId = annotation ? record?.[annotation] : null;
  if (typeof walletId === "string" && walletId.length > 0) {
    return { ...base, kind: "ours", walletId };
  }
  return { ...base, kind: "external", walletId: null };
}

// A reverted or zero movement has no direction; its recipient may be a token contract.
export function counterpartyField(
  record: Record<string, unknown> | null | undefined,
): "sender_address" | "recipient_address" | null {
  const amount = record?.wallet_amount;
  if (record?.state === "reverted" || !isNonZeroExactDecimal(amount)) return null;
  return isPositiveExactDecimal(amount) ? "sender_address" : "recipient_address";
}
