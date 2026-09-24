import type { ConsoleTone } from "./consoleTone.js";
import { canonicalExactDecimal } from "./exactDecimal.js";
import { formatConsoleDateTime } from "./consoleDate.js";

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
    ? { text: `${UNPROVABLE}, so the first Count sets its starting balance.`, alert: false }
    : { text: "Treasury history failed. Run history-resume to retry.", alert: true };
}

// How the network is, not a failure: the first Count stands in for the history.
const unprovable = (history: unknown, code: unknown) => history === "failed" && code === HISTORY_UNCERTIFIABLE;

export type NetworkStatus = { label: string; tone: ConsoleTone };

// `checkpoint` is the live canonical stream's row; none means this deployment does not scan the network.
export function networkStatus(checkpoint: ChainRow | undefined, history: unknown, now: number, historyFailure?: unknown): NetworkStatus {
  if (!checkpoint) return { label: "Not running", tone: "neutral" };
  if (checkpoint.halted_at) return { label: "Halted", tone: "negative" };
  if (history === "failed" && !unprovable(history, historyFailure)) return { label: "History failed", tone: "negative" };
  if (chainScannerState(checkpoint, now) !== "Scanning") return { label: "Not running", tone: "warning" };
  const behind = blocksBehind(checkpoint);
  if (behind) return { label: behind, tone: "warning" };
  return unprovable(history, historyFailure) ? { label: "History not provable", tone: "neutral" } : { label: "Healthy", tone: "positive" };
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
  historyFailure?: unknown,
): string[] {
  const parts: string[] = [];
  if (checkpoint && !checkpoint.halted_at) parts.push(blocksBehind(checkpoint) ?? "at head");
  if (checkpoint) {
    parts.push(chainTimestamp(checkpoint.last_successful_scan_at) === null ? "never scanned" : `scanned ${chainAge(checkpoint.last_successful_scan_at, now)}`);
  }
  if (unprovable(history, historyFailure)) {
    parts.push("history not provable");
  } else if (typeof history === "string" && history !== "") {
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

/** Whether the ledger counts treasury top-ups by itself (treasury_funding_status), and since when. */
export type FundingState = { counted: boolean; reason: string | null; counted_since: string | null };

export type FundingNote = { text: string; tip: string; warn: boolean };

type FundingText = { text: (symbol: string) => string; tip: string; warn?: true };

const FIRST_COUNT: FundingText = {
  text: (symbol) => `${symbol} top-ups count by themselves after the first Count.`,
  tip: `${UNPROVABLE}, so the first Count sets its starting balance.`,
  warn: true,
};

const FUNDING: Record<string, FundingText> = {
  family_off: {
    text: (symbol) => `${symbol} top-ups do not count by themselves.`,
    tip: "This treasury does not qualify for automatic counting, so each top-up shows as a gap to count by hand.",
  },
  needs_count: FIRST_COUNT,
  history_incomplete: {
    text: (symbol) => `${symbol} top-ups count by themselves once the treasury's history is read.`,
    tip: "This runs by itself. If the treasury history failed, run history-resume for it.",
  },
  history_unproven: {
    text: FIRST_COUNT.text,
    tip: "The node's history cannot prove the treasury's starting balance, so the first Count sets it.",
    warn: true,
  },
  over_the_cap: {
    text: (symbol) => `${symbol} top-ups do not count by themselves: too many past movements to post at once.`,
    tip: "It re-checks every hour but will not clear by itself. A Count of the gap covers the backlog and starts counting.",
    warn: true,
  },
  catching_up: {
    text: (symbol) => `${symbol} top-ups will be counted on the next pass.`,
    tip: "Nothing to do: this clears by itself.",
  },
};

// family_off: the treasury is not in treasury_funding_networks.
const SIGNER_ADDRESS = "Automatic counting needs this treasury to be the payout signer's own address. Until it is, each top-up shows as a gap to count by hand.";
const FAMILY_OFF_TIPS: Record<string, string> = {
  bip122: "Only a segwit or taproot treasury bound to the payout signer counts top-ups by itself. Each top-up to this one shows as a gap to count by hand.",
  tron: SIGNER_ADDRESS,
  xrpl: SIGNER_ADDRESS,
  solana: SIGNER_ADDRESS,
  eip155: SIGNER_ADDRESS,
};

// One line per asset; an unknown reason is shown, never hidden.
export function fundingNote(
  symbol: string,
  funding: FundingState,
  namespace: unknown,
  historyFailure?: unknown,
): FundingNote {
  if (funding.counted) {
    const since = formatConsoleDateTime(funding.counted_since);
    return {
      text: `${symbol} top-ups count by themselves${since ? ` since ${since}` : ""}.`,
      tip: "Money sent to the treasury, or taken from it, outside Fiatless reaches the ledger as it confirms.",
      warn: false,
    };
  }
  const reason = funding.reason ?? "";
  // history_incomplete where the treasury's history cannot be certified: it is never read.
  const known = reason === "history_incomplete" && historyFailure === HISTORY_UNCERTIFIABLE ? FIRST_COUNT
    : Object.hasOwn(FUNDING, reason) ? FUNDING[reason] : undefined;
  if (!known) {
    return { text: `${symbol} top-ups do not count by themselves.`, tip: `No description for '${reason}'.`, warn: true };
  }
  const familyOff = typeof namespace === "string" && Object.hasOwn(FAMILY_OFF_TIPS, namespace) ? FAMILY_OFF_TIPS[namespace] : undefined;
  return { text: known.text(symbol), tip: reason === "family_off" ? familyOff ?? known.tip : known.tip, warn: known.warn === true };
}
