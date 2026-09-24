import type { ConsoleTone } from "./consoleTone.js";
import { canonicalExactDecimal } from "./exactDecimal.js";

export type ChainRow = Record<string, unknown>;

/** AdminForth expands foreign keys into { pk, label } in list responses. */
export function chainRecordId(value: unknown): string {
  if (typeof value === "string") return value;
  return value && typeof value === "object" && "pk" in value ? String(value.pk ?? "") : "";
}

export function chainTimestamp(value: unknown): number | null {
  if (typeof value !== "string" || !value) return null;
  const at = Date.parse(value);
  return Number.isFinite(at) ? at : null;
}

export function chainAge(value: unknown, now: number): string {
  const at = chainTimestamp(value);
  if (at === null) return "not recorded";
  const seconds = Math.max(0, Math.floor((now - at) / 1000));
  if (seconds < 60) return `${seconds} s ago`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min ago`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} h ago`;
  return `${Math.floor(seconds / 86400)} d ago`;
}

export function chainScannerState(row: ChainRow, now: number): "Scanning" | "Stalled" | "Halted" | "Waiting" {
  if (row.halted_at) return "Halted";
  const scanned = chainTimestamp(row.last_successful_scan_at);
  if (scanned === null) return "Waiting";
  if (row.scanner_stale !== false || now - scanned >= 300_000) return "Stalled";
  return "Scanning";
}

/** Keep positions exact, including values beyond JavaScript's safe integers. */
export function chainPosition(value: unknown): string {
  if (typeof value === "number" && !Number.isSafeInteger(value)) return "—";
  const raw = String(value ?? "");
  return /^\d+$/.test(raw) ? BigInt(raw).toLocaleString("en-US") : "—";
}

function blocksBehind(checkpoint: ChainRow): string | null {
  const lag = String(checkpoint.scanner_lag ?? "");
  if (!/^\d+$/.test(lag) || BigInt(lag) === 0n) return null;
  return `${chainPosition(lag)} ${lag === "1" ? "block" : "blocks"} behind`;
}

// history-resume cannot help: the enrollment pass fails an uncertifiable treasury again.
export const HISTORY_UNCERTIFIABLE = "history_main_wallet_uncertifiable";
const UNPROVABLE = "This network cannot prove the treasury's history";

/** The network page's line for a failed treasury history; an alert only where history-resume can fix it. */
export function treasuryHistoryFailure(code: unknown): { text: string; alert: boolean } {
  return code === HISTORY_UNCERTIFIABLE
    ? { text: `${UNPROVABLE}, so top-ups to the treasury are not counted.`, alert: false }
    : { text: "Treasury history failed. Run history-resume to retry.", alert: true };
}

export type NetworkStatus = { label: string; tone: ConsoleTone };

// `checkpoint` is the live canonical stream's row; none means this deployment does not scan the network.
export function networkStatus(checkpoint: ChainRow | undefined, history: unknown, now: number): NetworkStatus {
  if (!checkpoint) return { label: "Not running", tone: "neutral" };
  if (checkpoint.halted_at) return { label: "Halted", tone: "negative" };
  if (history === "failed") return { label: "History failed", tone: "negative" };
  if (chainScannerState(checkpoint, now) !== "Scanning") return { label: "Not running", tone: "warning" };
  const behind = blocksBehind(checkpoint);
  return behind ? { label: behind, tone: "warning" } : { label: "Healthy", tone: "positive" };
}

export type SweepSnapshot = { lane_enabled: boolean; assets: { minimum_sweep_amount: string | null }[] };

// A policy row is what the lane sweeps by; sweep_enabled alone is not one.
export function sweepingLabel(sweep: SweepSnapshot | undefined): string {
  if (!sweep) return "—";
  if (!sweep.lane_enabled) return "Off";
  const count = sweep.assets.filter((asset) => asset.minimum_sweep_amount !== null).length;
  if (count === 0) return "No policy";
  return `${count} ${count === 1 ? "asset" : "assets"}`;
}

export type ConfirmationRule = { mode: string; required_confirmation_count: number | null; target_phase: string | null };

/** The network page's one-line summary under its heading. */
export function networkHeadline(
  checkpoint: ChainRow | undefined,
  history: unknown,
  rule: ConfirmationRule | null | undefined,
  now: number,
): string[] {
  const parts: string[] = [];
  if (checkpoint && !checkpoint.halted_at) parts.push(blocksBehind(checkpoint) ?? "at head");
  if (checkpoint) {
    parts.push(chainTimestamp(checkpoint.last_successful_scan_at) === null ? "never scanned" : `scanned ${chainAge(checkpoint.last_successful_scan_at, now)}`);
  }
  if (typeof history === "string" && history !== "") {
    parts.push(history === "completed" ? "history complete" : `history ${history.replaceAll("_", " ")}`);
  }
  if (rule?.mode === "count" && rule.required_confirmation_count !== null) {
    parts.push(`${rule.required_confirmation_count} confirmations required`);
  } else if (rule?.target_phase) {
    parts.push(`confirms when ${rule.target_phase.replaceAll("_", " ")}`);
  }
  return parts;
}

function exact(value: string): string {
  try {
    return canonicalExactDecimal(value);
  } catch {
    return value;
  }
}

/** "≥ 10", or "≥ 10 · keep 2"; the amounts stay exact. */
export function sweepPolicyText(minimum: string | null, retain: string | null): string {
  if (minimum === null) return "—";
  const kept = retain === null ? "0" : exact(retain);
  return `≥ ${exact(minimum)}${kept === "0" ? "" : ` · keep ${kept}`}`;
}

const ADDRESS_SEGMENT: Record<string, string> = { tx: "address", transaction: "address", transactions: "accounts" };

// Derived from the network's transaction template; an unknown shape gets no link rather than a wrong one.
export function explorerAddressUrl(template: unknown, address: unknown, chainCode: unknown): string | null {
  if (typeof template !== "string" || typeof address !== "string" || address === "") return null;
  const match = /\/(tx|transaction|transactions)\/\{\{tx_id\}\}/.exec(template);
  if (!match) return null;
  const segment = chainCode === "solana" ? "account" : ADDRESS_SEGMENT[match[1]];
  const href = template.replace(match[0], `/${segment}/${encodeURIComponent(address)}`);
  try {
    const url = new URL(href);
    return url.protocol === "https:" && !url.username && !url.password ? href : null;
  } catch {
    return null;
  }
}

/** An asset whose treasury top-ups the ledger does not count, and why (treasury_funding_status). */
export type TreasuryFunding = { blockchain_id: string; chain_asset_id: string; reason: string };

export type FundingNote = { key: string; text: string; tip: string; warn: boolean };

type FundingText = { text: (symbol: string) => string; tip: string; warn?: true };

const FUNDING: Record<string, FundingText> = {
  family_off: {
    text: (symbol) => `${symbol} top-ups to the treasury are not counted.`,
    tip: "Nothing to fix: this network cannot prove the treasury's full history, so a top-up stays on chain without raising the balance.",
  },
  history_incomplete: {
    text: (symbol) => `${symbol} top-ups are not counted until the treasury's history is read.`,
    tip: "This runs by itself. If the treasury history failed, run history-resume for it.",
  },
  history_unproven: {
    text: (symbol) => `${symbol} top-ups are not counted: the treasury's history does not reach its first ledger.`,
    tip: "The node's history cannot prove the treasury's starting balance, so a top-up stays on chain without raising the balance.",
    warn: true,
  },
  over_the_cap: {
    text: (symbol) => `${symbol} top-ups are not counted: too many past movements to post at once.`,
    tip: "It re-checks every hour but will not clear by itself. Ask an engineer to post the backlog.",
    warn: true,
  },
  catching_up: {
    text: (symbol) => `${symbol} top-ups will be counted on the next pass.`,
    tip: "Nothing to do: this clears by itself.",
  },
};

// history_incomplete where the treasury's history cannot be certified: it is never read.
const UNCERTIFIED_HISTORY: FundingText = {
  text: FUNDING.family_off.text,
  tip: `${UNPROVABLE}, so a top-up stays on chain without raising the balance.`,
};

// family_off outside EVM means the treasury itself does not qualify (treasury_funding_networks).
const SIGNER_ADDRESS = "Counting needs this treasury to be the payout signer's own address. Until it is, a top-up stays on chain without raising the balance.";
const FAMILY_OFF_TIPS: Record<string, string> = {
  bitcoin: "Only a segwit or taproot treasury bound to the payout signer counts top-ups. A top-up to this one stays on chain without raising the balance.",
  tron: SIGNER_ADDRESS,
  xrpl: SIGNER_ADDRESS,
  solana: SIGNER_ADDRESS,
};

// One line per asset whose treasury top-ups are not counted; an asset known to be inactive gets none.
export function fundingNotes(
  funding: readonly Pick<TreasuryFunding, "chain_asset_id" | "reason">[],
  assets: readonly { id: string; symbol: string; state?: string }[],
  chainCode: unknown,
  historyFailure?: unknown,
): FundingNote[] {
  const familyOff = typeof chainCode === "string" && Object.hasOwn(FAMILY_OFF_TIPS, chainCode) ? FAMILY_OFF_TIPS[chainCode] : undefined;
  const notes: FundingNote[] = [];
  for (const row of funding) {
    const asset = assets.find((candidate) => candidate.id === row.chain_asset_id);
    if (asset?.state !== undefined && asset.state !== "active") continue;
    const symbol = asset?.symbol || `Asset ${row.chain_asset_id.slice(0, 8)}`;
    const known = row.reason === "history_incomplete" && historyFailure === HISTORY_UNCERTIFIABLE ? UNCERTIFIED_HISTORY
      : Object.hasOwn(FUNDING, row.reason) ? FUNDING[row.reason] : undefined;
    const tip = row.reason === "family_off" ? familyOff ?? known?.tip : known?.tip;
    notes.push(known && tip
      ? { key: row.chain_asset_id, text: known.text(symbol), tip, warn: known.warn === true }
      : { key: row.chain_asset_id, text: `${symbol} top-ups to the treasury are not counted.`, tip: `No description for '${row.reason}'.`, warn: true });
  }
  return notes.sort((a, b) => Number(b.warn) - Number(a.warn) || a.text.localeCompare(b.text));
}
