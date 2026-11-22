// Custody against the ledger (GET /api/v1/admin/treasury) and the Count's rules: the dialog and the door run the same checks.
import { can } from "./can.js";
import type { ConsoleTone } from "./consoleTone.js";
import type { DeploymentMode } from "./deploymentMode.js";
import { canonicalExactDecimal, formatAssetAmount, isPositiveExactDecimal } from "./exactDecimal.js";
import { errorMessageOf, isUuid, validateAmount, type Validation } from "./withdrawalForm.js";

export const COUNT_DOOR = "custom:treasury.count";

export const ON_CHAIN_TIP = "What our addresses hold on chain at the last reading: the treasury, and deposits not yet swept.";
export const READY_TIP = "What a new payout can take now: within the ledger's available amount and what the treasury can send, after fees and what it must keep.";

type LastCount = { position: number; at: string; by: string; amount: string };

export type TreasuryAsset = {
  asset_id: string;
  symbol: string;
  decimals: number | null;
  custody: {
    amount: string;
    treasury: string;
    deposits: string;
    deposits_complete: boolean;
    // Not in amount, and never in the gap.
    staked?: string | null;
    position: number;
    block_hash: string | null;
    read_at: string;
    source: string;
  } | null;
  counted: string | null;
  gap: string | null;
  gap_state: string;
  not_settled_reason: string | null;
  ledger: { confirmed: string; held: string; available: string };
  payable: string;
  // Why payable reads 0, since when; null while nothing refuses the asset.
  transfer_refusal?: { code: string; since: string } | null;
  funding: { counted: boolean; reason: string | null; counted_since: string | null; last_count: LastCount | null };
};

export type TreasuryNetwork = { network_id: string; name: string; namespace: string; assets: TreasuryAsset[] };

type Words = { text: string; person?: true };

// `person`: no lane of ours clears it.
export const NOT_SETTLED: Record<string, Words> = {
  not_read: { text: "Not read yet" },
  evaluating: { text: "Checking the latest reading" },
  awaiting_new_reading: { text: "Counted at this reading; waiting for the next one" },
  not_covered: { text: "Waiting for the scanner to reach the reading" },
  reading_orphaned: { text: "The reading's block left the chain; waiting for a new reading" },
  payout_landed_after_failure: { text: "A payout marked failed landed on chain", person: true },
  sweep_in_reconciliation: { text: "A consolidation is waiting for reconciliation", person: true },
  account_frozen: { text: "A reorg froze this asset's ledger account", person: true },
  movement_unconfirmed: { text: "Waiting for a treasury movement to confirm" },
  payout_unsettled: { text: "Waiting for a payout to settle" },
  sweep_unlinked: { text: "Waiting for a consolidation to be linked" },
  movement_unposted: { text: "Waiting for a treasury movement to reach the ledger" },
};

export function notSettledWords(reason: unknown): Words {
  if (typeof reason === "string" && Object.hasOwn(NOT_SETTLED, reason)) return NOT_SETTLED[reason];
  return { text: `Not settled (${typeof reason === "string" && reason !== "" ? reason : "no reason given"})`, person: true };
}

function sized(value: unknown, symbol: string): { text: string; exact: string } {
  const amount = formatAssetAmount(value);
  const text = amount.text.replace(/^-/, "");
  return { text: `${text}${amount.truncated ? "…" : ""} ${symbol}`, exact: `${amount.exact.replace(/^-/, "")} ${symbol}` };
}

export type GapLine = { text: string; tone: ConsoleTone; exact: string | null };

// What the ledger has not counted, the alarm, or why there is no gap to show.
export function gapLine(asset: TreasuryAsset): GapLine | null {
  switch (asset.gap_state) {
    case "none":
      return null;
    case "countable": {
      const gap = sized(asset.gap, asset.symbol);
      return { text: `${gap.text} not counted`, tone: "warning", exact: gap.exact };
    }
    case "negative": {
      const gap = sized(asset.gap, asset.symbol);
      return { text: `The ledger counts ${gap.text} more than the chain holds`, tone: "negative", exact: gap.exact };
    }
    default: {
      const words = notSettledWords(asset.gap_state === "not_settled" ? asset.not_settled_reason : asset.gap_state);
      return { text: words.text, tone: words.person ? "warning" : "neutral", exact: null };
    }
  }
}

export type CountOffer = "count" | "start" | null;

// A positive gap is counted; no gap on an asset waiting for its first Count is a start. A negative gap is an alarm, with no button.
export function countOffer(adminUser: unknown, asset: TreasuryAsset): CountOffer {
  if (!can(adminUser, COUNT_DOOR) || asset.custody === null) return null;
  if (asset.gap_state === "countable") return validateAmount(asset.gap).ok ? "count" : null;
  return asset.gap_state === "none" && asset.funding?.reason === "needs_count" ? "start" : null;
}

export function stakedText(asset: TreasuryAsset): { text: string; title: string } | null {
  const staked = asset.custody?.staked;
  if (!isPositiveExactDecimal(staked)) return null;
  const amount = sized(staked, asset.symbol);
  return { text: `${amount.text} staked`, title: `${amount.exact} staked at the treasury: not spendable, and not in On chain` };
}

// Beside "Ready to pay out": why it reads 0, since when, and what lifts it.
export function refusalLine(asset: TreasuryAsset, formatDate: (value: unknown) => string): string | null {
  const refusal = asset.transfer_refusal;
  if (!refusal) return null;
  const since = formatDate(refusal.since) || "an unknown time";
  if (refusal.code === "token_refuses_the_treasury") {
    return `${asset.symbol} refuses the treasury's own transfer since ${since}: its sweeps wait and its payouts fail. ` +
      `Settle it with the issuer; this lifts by itself once ${asset.symbol} accepts the treasury's own transfer again.`;
  }
  if (refusal.code === "node_refuses_the_transfer") {
    return `The network's node refuses ${asset.symbol} payouts since ${since}: they fail before signing. ` +
      `The server log names its answer ("the node refuses a payout"); this lifts by itself once a payout's dry run passes.`;
  }
  return `${asset.symbol} payouts are refused since ${since} (${refusal.code || "no cause given"}).`;
}

export function payableOf(networks: unknown, assetId: string): string | null {
  if (!Array.isArray(networks)) return null;
  for (const network of networks as { assets?: unknown }[]) {
    for (const asset of Array.isArray(network?.assets) ? (network.assets as Partial<TreasuryAsset>[]) : []) {
      if (asset?.asset_id === assetId) return typeof asset.payable === "string" ? asset.payable : null;
    }
  }
  return null;
}

export function lastCountText(asset: TreasuryAsset, formatDate: (value: unknown) => string): string | null {
  const last = asset.funding?.last_count;
  if (!last) return null;
  if (!isPositiveExactDecimal(last.amount)) return `Counting started by ${last.by}, ${formatDate(last.at)}`;
  return `Last count: ${sized(last.amount, asset.symbol).text} by ${last.by}, ${formatDate(last.at)}`;
}

const COUNT_REASON_LIMIT = 200;

/**
 * The backend's text rule (ops' printableText): letters, marks, numbers, punctuation, symbols and spaces only, so no
 * control or format character, no line or paragraph separator and nothing unassigned, and at least one a reader sees.
 */
export function readableText(text: string): boolean {
  return !/[^\p{L}\p{M}\p{N}\p{P}\p{S}\p{Zs}]/u.test(text) &&
    /[\p{L}\p{N}\p{P}\p{S}]/u.test(text.replace(/[\u2800\p{Default_Ignorable_Code_Point}]/gu, ""));
}

// The backend's rule: trimmed, 1 to 200 characters, readable.
export function checkCountReason(value: unknown): Validation<string> {
  const reason = typeof value === "string" ? value.trim() : "";
  if (reason === "") return { ok: false, error: "A reason is required" };
  if (/[\p{Cc}\p{Zl}\p{Zp}]/u.test(reason)) return { ok: false, error: "Keep the reason on one line" };
  if (!readableText(reason)) return { ok: false, error: "Write the reason in visible characters: no invisible or unassigned ones" };
  if ([...reason].length > COUNT_REASON_LIMIT) {
    return { ok: false, error: `The reason is too long: at most ${COUNT_REASON_LIMIT} characters` };
  }
  return { ok: true, value: reason };
}

// Trailing zeros aside, the typed amount is the gap itself.
export function typedBack(typed: unknown, gap: string): boolean {
  const text = typeof typed === "string" ? typed.trim() : "";
  if (!validateAmount(text).ok) return false;
  try {
    return canonicalExactDecimal(text) === canonicalExactDecimal(gap);
  } catch {
    return false;
  }
}

export type CountSubmission = {
  network_id: string;
  chain_asset_id: string;
  position: number;
  expected_gap: string;
  reason: string;
};

/** What the dialog posts; typed_amount never leaves the console. */
export function countBody(networkId: string, asset: TreasuryAsset, reason: string, typed: string) {
  return {
    network_id: networkId,
    chain_asset_id: asset.asset_id,
    position: asset.custody?.position,
    expected_gap: asset.gap,
    reason,
    typed_amount: typed,
  };
}

// The trust boundary: on mainnet the operator must have typed the amount back.
export function parseCountSubmission(body: unknown, mode: DeploymentMode): Validation<CountSubmission> {
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  if (!isUuid(input.network_id) || !isUuid(input.chain_asset_id)) {
    return { ok: false, error: "A network id and a chain asset id are required" };
  }
  const position = input.position;
  if (typeof position !== "number" || !Number.isSafeInteger(position) || position < 0) {
    return { ok: false, error: "The reading's position must be a whole number" };
  }
  const gap = typeof input.expected_gap === "string" ? input.expected_gap.trim() : "";
  // "0" starts counting and credits nothing, so there is no amount to type back.
  const start = gap === "0";
  if (!start && !validateAmount(gap).ok) return { ok: false, error: "The amount to count must be a positive decimal, or 0 to start counting" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  if (mode === "mainnet" && !start && !typedBack(input.typed_amount, gap)) {
    return { ok: false, error: "Type the amount exactly as shown to count it" };
  }
  return {
    ok: true,
    value: { network_id: input.network_id, chain_asset_id: input.chain_asset_id, position, expected_gap: gap, reason: reason.value },
  };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toCountRequest(submission: CountSubmission, consoleAuditEventId: string) {
  return {
    network_id: submission.network_id,
    chain_asset_id: submission.chain_asset_id,
    position: submission.position,
    expected_gap: submission.expected_gap,
    reason: submission.reason,
    console_audit_event_id: consoleAuditEventId,
  };
}

const REFUSALS: Record<string, string> = {
  reading_moved: "Nothing was counted: the treasury was read again. Review the new gap, then count.",
  count_stale: "Nothing was counted: the gap changed or was just counted. Review the new gap.",
  nothing_to_count: "Nothing was counted: the ledger already counts everything the treasury holds.",
  negative_gap: "Nothing was counted: the ledger counts more than the treasury holds. That is an alarm, not a count.",
};

// What a landed Count did, from the backend's answer: a start credits nothing.
export function countedMessage(body: unknown, symbol: string, starting: boolean): string {
  if (starting) return `${symbol} top-ups now count by themselves.`;
  const gap = (body as { gap?: unknown } | null)?.gap;
  if (!isPositiveExactDecimal(gap)) return `Counted ${symbol}.`;
  const amount = formatAssetAmount(gap);
  return `Counted ${amount.text}${amount.truncated ? "…" : ""} ${symbol}.`;
}

export function countRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const { code, rule } = error as { code?: unknown; rule?: unknown };
    if (code === "not_settled") {
      const words = notSettledWords(rule);
      const text = words.text.charAt(0).toLowerCase() + words.text.slice(1);
      return `Nothing was counted: ${text}. ${words.person ? "Resolve it first." : "Try again once it clears."}`;
    }
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
