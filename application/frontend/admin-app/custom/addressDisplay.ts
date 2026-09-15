// How a counterparty address reads on the Transactions list.
//
// Two questions decide the cell: is this address one this deployment controls,
// and what is the short form. The first is answered server-side by the
// resource's list hook (resources/wallet_transactions.ts), because the view
// carries no wallet address and the browser must not be handed every address
// this deployment owns to work it out.
//
// The Wallets screens keep the full address. Shortening belongs where a column
// competes for width with five others, not where the address IS the record.

/** Keys the list hook writes onto each row, one per address column. */
export const ADDRESS_ANNOTATIONS: Record<string, string> = {
  sender_address: "_sender_wallet_id",
  recipient_address: "_recipient_wallet_id",
};

/** Set by the hook when it could not answer the question at all. */
export const ADDRESSES_UNRESOLVED = "_addresses_unresolved";

/**
 * The chain logo for the row's blockchain, written by the same hook.
 *
 * It comes from `chains.logo_url` ("/static/trx.svg"), not from
 * `blockchains.logo_url`, which db_init.go seeds as an empty string on all
 * twelve networks. The logo belongs to the family, and both of a family's
 * networks share it.
 */
export const CHAIN_LOGO_ANNOTATION = "_chain_logo_url";

/**
 * The row's explorer URL, written by the same hook.
 *
 * Built server-side because the spelling each explorer wants differs per
 * family (custom/explorerLink.ts); null when there is nothing safe to build,
 * and the hash then renders as plain text.
 */
export const EXPLORER_TX_ANNOTATION = "_explorer_tx_url";

/**
 * The primary key behind a foreign-resource column.
 *
 * AdminForth rewrites such a column before an `afterDatasourceResponse` hook
 * ever sees it: `item[col.name] = targetDataMap[item[col.name]]`
 * (adminforth/dist/modules/restApi.js), turning the uuid into
 * `{ label, pk }` so the cell can print "Tron (NILE)". A hook that reads the
 * column expecting a uuid gets an object and silently annotates nothing --
 * which is exactly how the chain logo and the explorer link came back empty
 * while the plain-string address columns beside them worked.
 *
 * Accepts both shapes, because the rewrite only happens for columns that
 * declare a `foreignResource`, and only on the paths that post-process.
 */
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
  /** The full value, for the tooltip and for copying. */
  full: string;
  /** The shortened form the cell prints. */
  short: string;
  kind: AddressKind;
  /** The wallet to link to, when this is one of ours. */
  walletId: string | null;
};

const HEAD = 6;
const TAIL = 4;

/**
 * A recognisable middle-truncation of an address.
 *
 * Both ends are kept because that is what an operator compares against an
 * explorer or a ticket: a leading run alone matches many of this deployment's
 * own addresses, which share a derivation prefix on several chains. Anything
 * short enough to show whole is shown whole rather than gaining an ellipsis
 * that saves nothing.
 */
export function shortAddress(value: unknown): string {
  const address = typeof value === "string" ? value : "";
  if (address.length <= HEAD + TAIL + 1) return address;
  return `${address.slice(0, HEAD)}…${address.slice(-TAIL)}`;
}

/**
 * What one address cell should render.
 *
 * `unknown` is a real answer, not a default: when the hook could not resolve
 * ownership it says so, and the cell stays neutral rather than calling a
 * wallet of ours external. Claiming "external" on an address this deployment
 * owns is the mistake worth avoiding -- it invites an operator to treat a
 * sweep as a payout.
 */
export function addressIdentity(
  record: Record<string, unknown> | null | undefined,
  field: string,
): AddressIdentity {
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
