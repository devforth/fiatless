// Shared by the route (the trust boundary) and the New payout page. Chain rules stay in the backend, whose refusal is shown verbatim.
import { networkTitle } from "./chainHue.js";
import { addExactDecimals, canonicalExactDecimal, isPositiveExactDecimal, multiplyExactDecimals } from "./exactDecimal.js";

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

// Mirrors internal/withdrawaldestination: only XRPL takes a tag, and no chain takes a memo.
export function usesDestinationTag(chainCode: unknown): boolean {
  return chainCode === "xrpl";
}

// Solana token withdrawals name the wallet owner; the lane derives the token account.
export function destinationTypeFor(standard: unknown): DestinationType {
  return standard === "solana_spl" || standard === "solana_token_2022" ? "wallet_owner" : "address";
}

// Never a Number: the string that passes is the one sent. Null decimals (XRPL) leave precision to the backend.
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

export function validateTag(raw: unknown): Validation<number | null> {
  if (raw === undefined || raw === null || raw === "") return { ok: true, value: null };
  const text = typeof raw === "number" && Number.isInteger(raw) ? String(raw) : raw;
  if (typeof text !== "string" || !XRPL_TAG.test(text) || Number(text) > MAX_XRPL_TAG) {
    return { ok: false, error: "Destination tag must be a whole number from 0 to 4294967295" };
  }
  return { ok: true, value: Number(text) };
}

export interface WithdrawalSubmission {
  /** Minted once per submission; becomes the backend's Idempotency-Key. */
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
  /** console:<submission id>: the backend replays a reference at any age, the key for 24 hours only. */
  external_id: string;
}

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

export function toCreateWithdrawalRequest(submission: WithdrawalSubmission): CreateWithdrawalRequest {
  const { type, address, tag } = submission.destination;
  return {
    source: "treasury",
    asset_id: submission.asset_id,
    amount: submission.amount,
    destination: tag === null ? { type, address } : { type, address, tag },
    fee_policy: submission.fee_policy,
    external_id: `console:${submission.submission_id}`,
  };
}

// Backend errors are { error: { code, message } }, console routes' are { error: "…" }; the code is kept for tickets.
export function errorMessageOf(body: unknown, status: number): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (typeof error === "string" && error !== "") return error;
  const envelope = error as { code?: unknown; message?: unknown } | null | undefined;
  if (typeof envelope?.message === "string" && envelope.message !== "") {
    return typeof envelope.code === "string" ? `${envelope.message} (${envelope.code})` : envelope.message;
  }
  return `The request failed with status ${status}`;
}

export interface AssetOption {
  value: string;
  label: string;
  symbol: string;
  coinId: string;
  network: string;
  /** The network as people say it ("Tron Nile") and its chain's name for the dot ("Tron"). */
  networkTitle: string;
  chain: string;
  networkId: string;
  chainCode: string;
  standard: string;
  decimals: number | null;
  usesTag: boolean;
  destinationType: DestinationType;
}

// Only what can be paid out. Symbols repeat across networks (USDT on Tron and Ethereum), so every label names its network.
export function assetOptions(assets: unknown[], networks: unknown[]): AssetOption[] {
  const networkById = new Map<string, { name: string; chain_code: string; mode: unknown }>();
  for (const network of networks as Array<Record<string, unknown>>) {
    if (typeof network?.id === "string") {
      networkById.set(network.id, {
        name: String(network.name ?? network.id),
        chain_code: String(network.chain_code ?? ""),
        mode: network.network,
      });
    }
  }
  const options: AssetOption[] = [];
  for (const asset of assets as Array<Record<string, unknown>>) {
    if (typeof asset?.id !== "string") continue;
    if ((asset.capabilities as { withdraw?: unknown } | undefined)?.withdraw !== true) continue;
    const networkId = String(asset.network_id ?? "");
    const network = networkById.get(networkId) ?? { name: "unknown network", chain_code: "", mode: "" };
    const symbol = String(asset.symbol ?? asset.asset_key ?? asset.id);
    options.push({
      value: asset.id,
      label: `${symbol} · ${network.name}`,
      symbol,
      coinId: String(asset.coin_id ?? ""),
      network: network.name,
      networkTitle: networkTitle(network.name, network.mode),
      chain: network.name,
      networkId,
      chainCode: network.chain_code,
      standard: String(asset.standard ?? ""),
      decimals: typeof asset.decimals === "number" ? asset.decimals : null,
      usesTag: usesDestinationTag(network.chain_code),
      destinationType: destinationTypeFor(asset.standard),
    });
  }
  return options.sort((a, b) => a.network.localeCompare(b.network) || a.symbol.localeCompare(b.symbol));
}

export type PayoutNetwork = { id: string; title: string; chain: string; assets: AssetOption[] };

/** The New payout pickers: each network with something payable, and its assets, native first. */
export function payoutNetworks(options: AssetOption[]): PayoutNetwork[] {
  const byId = new Map<string, PayoutNetwork>();
  for (const option of options) {
    const entry = byId.get(option.networkId) ?? { id: option.networkId, title: option.networkTitle, chain: option.chain, assets: [] };
    entry.assets.push(option);
    byId.set(option.networkId, entry);
  }
  const native = (asset: AssetOption) => (asset.standard === "native" ? 0 : 1);
  return [...byId.values()]
    .map((network) => ({ ...network, assets: network.assets.sort((a, b) => native(a) - native(b) || a.symbol.localeCompare(b.symbol)) }))
    .sort((a, b) => a.title.localeCompare(b.title));
}

/** Every page of a console catalog route (custom:reference.read). */
export async function readCatalog(collection: "assets" | "networks", read: typeof fetch = fetch): Promise<unknown[]> {
  const items: unknown[] = [];
  let cursor: string | null = null;
  do {
    const query = new URLSearchParams({ limit: "100" });
    if (cursor) query.set("cursor", cursor);
    const response = await read(`/admin/api/${collection}?${query}`, { cache: "no-store" });
    const page = await response.json().catch(() => null);
    if (!response.ok) throw new Error(errorMessageOf(page, response.status));
    items.push(...(page?.data ?? []));
    cursor = page?.page?.next_cursor ?? null;
  } while (cursor);
  return items;
}

/** A typed field's problem in the page's few words, by the route's own rules; "" for a field left empty or fine. */
export function formProblems(input: {
  amount: string; decimals: number | null; address: string; tag: string; tagged: boolean;
}): { amount: string; to: string; tag: string } {
  const amount = input.amount.trim();
  const tag = input.tag.trim();
  return {
    amount: amount === "" || validateAmount(amount, input.decimals).ok ? ""
      : validateAmount(amount).ok ? `At most ${input.decimals} decimals` : "Use a number like 12.5",
    to: input.address.trim() === "" || validateAddress(input.address).ok ? "" : "One address, no spaces",
    tag: !input.tagged || tag === "" || validateTag(tag).ok ? "" : "Whole number up to 4294967295",
  };
}

/** What the treasury can still pay after this amount, or how short it is; null until both are known. */
export function leftAfter(available: string | null, amount: string): { short: boolean; value: string } | null {
  if (available === null) return null;
  try {
    const left = addExactDecimals(available, multiplyExactDecimals(amount, "-1"));
    return left.startsWith("-") ? { short: true, value: left.slice(1) } : { short: false, value: left };
  } catch {
    return null;
  }
}

/** The review's warnings: our own address, a missing tag, a short treasury, and that a sent payout is final. */
export function reviewWarnings(input: { own: OwnAddress | null; tagged: boolean; tag: string; short: string | null; symbol: string }): string[] {
  const warnings: string[] = [];
  const own = input.own ? ownAddressWarning(input.own) : "";
  if (own) warnings.push(own);
  if (input.tagged && input.tag === "") warnings.push("No tag. Check the recipient needs none.");
  // A payout over what the treasury can pay is still taken: it waits in the queue.
  if (input.short) warnings.push(`${input.short} ${input.symbol} short. It will wait for funds.`);
  warnings.push("A sent payout cannot be recalled.");
  return warnings;
}

export type SendOutcome =
  | { kind: "done"; id: string; status: string }
  | { kind: "unknown"; message: string }
  | { kind: "refused"; message: string };

// No answer, or a backend lost mid-call (502/504), may have queued it: only a retry of this same submission may follow.
export async function sendPayout(submission: WithdrawalSubmission, send: typeof fetch = fetch): Promise<SendOutcome> {
  let response: Response;
  try {
    response = await send("/admin/api/withdrawals", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(submission),
    });
  } catch {
    return { kind: "unknown", message: "The request did not complete." };
  }
  const payload = await response.json().catch(() => null);
  if (response.status === 502 || response.status === 504) return { kind: "unknown", message: errorMessageOf(payload, response.status) };
  if (!response.ok) return { kind: "refused", message: errorMessageOf(payload, response.status) };
  return { kind: "done", id: String(payload?.id ?? ""), status: String(payload?.status ?? "") };
}

export const SOLANA_RENT_EXEMPT_MINIMUM = "0.00089088";

/** An XRPL treasury's observed account reserve, in XRP. */
export type TreasuryReserve = { blockchain_id: string; reserve: string };

// What the treasury must keep, as the backend's gates count it; null is an XRPL reserve not observed or not readable.
export function treasuryFloor(
  row: { blockchain_id?: unknown; chain_code?: unknown; standard?: unknown },
  reserves: TreasuryReserve[] | null,
): string | null {
  if (row.standard !== "native") return "0";
  if (row.chain_code === "solana") return SOLANA_RENT_EXEMPT_MINIMUM;
  if (row.chain_code !== "xrpl") return "0";
  return reserves?.find((reserve) => reserve.blockchain_id === row.blockchain_id)?.reserve ?? null;
}

const NOT_SPENDABLE = "Payouts cannot use this balance right now.";

// Why the ledger answered spendable false, told apart as far as its figures allow; "" when it did not.
export function notSpendableReason(
  ledger: { confirmed?: unknown; held?: unknown; spendable?: unknown } | null | undefined,
  asset: Pick<AssetOption, "networkId" | "chainCode" | "standard" | "symbol">,
  reserves: TreasuryReserve[] | null,
): string {
  if (ledger?.spendable !== false) return "";
  const floor = treasuryFloor({ blockchain_id: asset.networkId, chain_code: asset.chainCode, standard: asset.standard }, reserves);
  if (floor === null) return reserves ? "Waiting for the treasury's XRPL reserve to be read." : NOT_SPENDABLE;
  try {
    const keep = canonicalExactDecimal(floor);
    const headroom = addExactDecimals(ledger.confirmed, multiplyExactDecimals(addExactDecimals(ledger.held, keep), "-1"));
    if (headroom.startsWith("-")) return keep === "0" ? NOT_SPENDABLE : `Below the ${keep} ${asset.symbol} the treasury must keep.`;
    if (canonicalExactDecimal(ledger.confirmed) === "0") return "Nothing confirmed to pay out.";
  } catch {
    return NOT_SPENDABLE;
  }
  // With money in the ledger, only a network or reorganisation fence is left.
  return "Payouts cannot use this balance until the network's scanner catches up or a reorganisation is resolved.";
}

// randomUUID exists only in secure contexts; getRandomValues keeps plain-http LAN consoles working.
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

/** What the destination-check route says about an address on the payout's network. */
export type OwnAddress = { kind: "treasury"; network: string } | { kind: "customer"; customer: string } | { kind: null };

export function ownAddressOf(row: { treasury?: unknown; customer?: unknown; chain_name?: unknown; network?: unknown } | undefined): OwnAddress {
  if (row?.treasury === true) return { kind: "treasury", network: networkTitle(row.chain_name, row.network) };
  if (typeof row?.customer === "string" && row.customer !== "") return { kind: "customer", customer: row.customer };
  return { kind: null };
}

// A warning, not a refusal (owner, 2026-09-23): the operator decides.
export function ownAddressWarning(own: OwnAddress): string {
  if (own.kind === "treasury") return `This is the ${own.network ? `${own.network} ` : ""}treasury.`;
  if (own.kind === "customer") return `This is customer ${own.customer}’s deposit address.`;
  return "";
}
