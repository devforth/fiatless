// Withdrawal form logic shared by the console route and the dialog. The route
// is the trust boundary and validates every submission with these; the dialog
// runs the same checks for immediate feedback. Neither restates a chain rule:
// the backend canonicalizes the address, checks precision against the asset
// and balance against the treasury, and its refusal reaches the operator
// verbatim. docs/openapi/fiatless-v1.yaml is the contract these mirror.
import { isPositiveExactDecimal } from "./exactDecimal.js";

export const FEE_POLICIES = ["slow", "normal", "fast"] as const;
export type FeePolicy = (typeof FEE_POLICIES)[number];

export type DestinationType = "address" | "wallet_owner";

/** The contract's PositiveExactAmountString: plain, unsigned, no exponent, no leading zeros, some non-zero digit. */
const PLAIN_POSITIVE_DECIMAL = /^(?=.*[1-9])(?:0|[1-9][0-9]*)(?:\.[0-9]+)?$/;
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
/** An XRPL destination tag is an unsigned 32-bit integer: at most ten digits, no leading zero. */
const XRPL_TAG = /^(?:0|[1-9][0-9]{0,9})$/;
const MAX_XRPL_TAG = 4294967295;
const MAX_ADDRESS_LENGTH = 512;

export type Validation<T> = { ok: true; value: T } | { ok: false; error: string };

export function isUuid(value: unknown): value is string {
  return typeof value === "string" && UUID.test(value);
}

/**
 * Which chains take which destination extras, mirrored from
 * internal/withdrawaldestination: only the XRPL family accepts a destination
 * tag, and a memo is refused on every chain in v1. So the dialog shows a tag
 * field for XRPL assets and no memo field at all.
 */
export function usesDestinationTag(chainCode: unknown): boolean {
  return chainCode === "xrpl";
}

/**
 * A Solana token withdrawal names the wallet OWNER and the lane derives the
 * token account; every other destination is a plain address. The backend
 * refuses the wrong type, so this only has to agree with it.
 */
export function destinationTypeFor(standard: unknown): DestinationType {
  return standard === "solana_spl" || standard === "solana_token_2022" ? "wallet_owner" : "address";
}

/**
 * The amount exactly as typed, or why it cannot be sent. It is never parsed
 * into a Number: the string that passes here is the string that goes on the
 * wire, and the backend normalizes scale itself ("125.500000" is stored as
 * "125.5"). `decimals` is the asset's, when known; null skips the precision
 * check (XRPL amounts have no fixed scale) and leaves it to the backend.
 */
export function validateAmount(raw: unknown, decimals: number | null = null): Validation<string> {
  if (typeof raw !== "string") return { ok: false, error: "Amount must be a decimal string" };
  if (!PLAIN_POSITIVE_DECIMAL.test(raw) || !isPositiveExactDecimal(raw)) {
    return { ok: false, error: "Amount must be a plain positive decimal such as 12.5" };
  }
  const fraction = raw.split(".")[1] ?? "";
  if (decimals !== null && fraction.length > decimals) {
    return { ok: false, error: `This asset has ${decimals} decimal places; ${fraction.length} were given` };
  }
  return { ok: true, value: raw };
}

export function validateAddress(raw: unknown): Validation<string> {
  const address = typeof raw === "string" ? raw.trim() : "";
  if (address === "") return { ok: false, error: "Destination address is required" };
  if (address.length > MAX_ADDRESS_LENGTH || /\s/.test(address)) {
    return { ok: false, error: "Destination address must be a single address" };
  }
  return { ok: true, value: address };
}

/** Empty means no tag. Accepts the typed digits or an already-parsed integer. */
export function validateTag(raw: unknown): Validation<number | null> {
  if (raw === undefined || raw === null || raw === "") return { ok: true, value: null };
  const text = typeof raw === "number" && Number.isInteger(raw) ? String(raw) : raw;
  if (typeof text !== "string" || !XRPL_TAG.test(text) || Number(text) > MAX_XRPL_TAG) {
    return { ok: false, error: "Destination tag must be a whole number from 0 to 4294967295" };
  }
  return { ok: true, value: Number(text) };
}

/** What the dialog sends the console route: the contract's fields plus the console's own two. */
export interface WithdrawalSubmission {
  /** Minted once per submission in the dialog; the backend's Idempotency-Key. See api/withdrawals.ts. */
  submission_id: string;
  asset_id: string;
  amount: string;
  destination: { type: DestinationType; address: string; tag: number | null };
  fee_policy: FeePolicy;
  /** The operator's words. Audit only; never sent to the backend. */
  reason: string;
}

/** The backend's CreateWithdrawalRequest and nothing else: it has additionalProperties: false. */
export interface CreateWithdrawalRequest {
  source: "treasury";
  asset_id: string;
  amount: string;
  destination: { type: DestinationType; address: string; tag?: number };
  fee_policy: FeePolicy;
}

/** The boundary check. Everything the browser sent is re-validated here; a bad field names itself. */
export function parseWithdrawalSubmission(body: unknown): Validation<WithdrawalSubmission> {
  if (typeof body !== "object" || body === null || Array.isArray(body)) {
    return { ok: false, error: "Submission must be a JSON object" };
  }
  const fields = body as Record<string, unknown>;
  const submissionId = fields.submission_id;
  if (!isUuid(submissionId)) return { ok: false, error: "Submission id must be a uuid" };
  const assetId = fields.asset_id;
  if (!isUuid(assetId)) return { ok: false, error: "Asset id must be a uuid" };
  const amount = validateAmount(fields.amount);
  if (!amount.ok) return amount;
  const destination = (
    typeof fields.destination === "object" && fields.destination !== null ? fields.destination : {}
  ) as Record<string, unknown>;
  const type = destination.type;
  if (type !== "address" && type !== "wallet_owner") {
    return { ok: false, error: "Destination type must be address or wallet_owner" };
  }
  const address = validateAddress(destination.address);
  if (!address.ok) return address;
  const tag = validateTag(destination.tag);
  if (!tag.ok) return tag;
  if (destination.memo !== undefined && destination.memo !== null) {
    return { ok: false, error: "Destination memo is not supported" };
  }
  const feePolicy = fields.fee_policy;
  if (!(FEE_POLICIES as readonly unknown[]).includes(feePolicy)) {
    return { ok: false, error: "Fee policy must be slow, normal or fast" };
  }
  const reason = typeof fields.reason === "string" ? fields.reason.trim() : "";
  if (reason === "") return { ok: false, error: "A reason is required" };
  return {
    ok: true,
    value: {
      submission_id: submissionId,
      asset_id: assetId,
      amount: amount.value,
      destination: { type, address: address.value, tag: tag.value },
      fee_policy: feePolicy as FeePolicy,
      reason,
    },
  };
}

/** The proxied body: the contract's shape, the amount untouched, the tag only when there is one. */
export function toCreateWithdrawalRequest(submission: WithdrawalSubmission): CreateWithdrawalRequest {
  const { type, address, tag } = submission.destination;
  return {
    source: "treasury",
    asset_id: submission.asset_id,
    amount: submission.amount,
    destination: tag === null ? { type, address } : { type, address, tag },
    fee_policy: submission.fee_policy,
  };
}

/** The confirmation sentence: every value the backend will act on, in plain words. */
export function describeWithdrawal(input: {
  amount: string;
  symbol: string;
  network: string;
  address: string;
  tag: number | null;
  feePolicy: string;
}): string {
  const tag = input.tag === null ? "" : ` (destination tag ${input.tag})`;
  return (
    `Send ${input.amount} ${input.symbol} on ${input.network} from the treasury ` +
    `to ${input.address}${tag} with fee policy ${input.feePolicy}.`
  );
}

/**
 * The backend answers { error: { code, message }, request_id }; the console's
 * own routes answer { error: "…" }. The message is shown as written, with the
 * stable code beside it because that is what a support ticket quotes.
 */
export function errorMessageOf(body: unknown, status: number): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (typeof error === "string" && error !== "") return error;
  const envelope = error as { code?: unknown; message?: unknown } | null | undefined;
  if (typeof envelope?.message === "string" && envelope.message !== "") {
    return typeof envelope.code === "string" ? `${envelope.message} (${envelope.code})` : envelope.message;
  }
  return `The request failed with status ${status}`;
}

/** One asset the operator can pick, with what the form needs to know about it. */
export interface AssetOption {
  value: string;
  label: string;
  symbol: string;
  network: string;
  decimals: number | null;
  usesTag: boolean;
  destinationType: DestinationType;
}

/**
 * Assets are scoped by network — the USDT on Tron and the USDT on Ethereum
 * are two rows with one symbol — so every label names the network, and an
 * asset the backend will not withdraw says so rather than failing later.
 */
export function assetOptions(assets: unknown[], networks: unknown[]): AssetOption[] {
  const networkById = new Map<string, { name: string; chain_code: string }>();
  for (const network of networks as Array<Record<string, unknown>>) {
    if (typeof network?.id === "string") {
      networkById.set(network.id, {
        name: String(network.name ?? network.id),
        chain_code: String(network.chain_code ?? ""),
      });
    }
  }
  const options: AssetOption[] = [];
  for (const asset of assets as Array<Record<string, unknown>>) {
    if (typeof asset?.id !== "string") continue;
    const network = networkById.get(String(asset.network_id)) ?? { name: "unknown network", chain_code: "" };
    const withdraw = (asset.capabilities as { withdraw?: unknown } | undefined)?.withdraw === true;
    const symbol = String(asset.symbol ?? asset.asset_key ?? asset.id);
    options.push({
      value: asset.id,
      label: `${symbol} · ${network.name}${withdraw ? "" : " (withdrawals disabled)"}`,
      symbol,
      network: network.name,
      decimals: typeof asset.decimals === "number" ? asset.decimals : null,
      usesTag: usesDestinationTag(network.chain_code),
      destinationType: destinationTypeFor(asset.standard),
    });
  }
  return options.sort((a, b) => a.network.localeCompare(b.network) || a.symbol.localeCompare(b.symbol));
}

/**
 * One id per submission. crypto.randomUUID exists only in a secure context
 * (https or localhost); getRandomValues exists everywhere, so a console served
 * over plain http on a LAN address still gets a v4 uuid instead of a TypeError
 * at the Review button.
 */
export function mintSubmissionId(
  source: {
    randomUUID?: () => string;
    getRandomValues: (array: Uint8Array<ArrayBuffer>) => Uint8Array<ArrayBuffer>;
  } = globalThis.crypto,
): string {
  if (typeof source.randomUUID === "function") return source.randomUUID();
  const bytes = source.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}
