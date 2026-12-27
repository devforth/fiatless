// The S network page and list: the status word, the hero's figures, what needs a person and the sweep line.
import {
  chainScannerState,
  blocksBehind,
  chainPosition,
  HISTORY_UNCERTIFIABLE,
  type ChainRow,
  type ConfirmationRule,
  type NetworkStatus,
} from "./chainStatus.js";
import {
  addExactDecimals,
  formatAssetAmount,
  isNonZeroExactDecimal,
  isPositiveExactDecimal,
  multiplyExactDecimals,
} from "../shared/exactDecimal.js";
import { agoText, homeHero, totalNote, usdText, type HomeRow } from "../shared/homeBalances.js";
import { DEFAULT_DOCS_URL } from "../shared/runbooks.js";
import type { UnreadableTransaction } from "../shared/consoleDoors.js";
import type { SweepState } from "../shared/sweeps.js";
import {
  countOffer,
  gapLine,
  shownOnChain,
  stakedText,
  type CountOffer,
  type TreasuryAsset,
  type TreasuryNetwork,
} from "../shared/treasuryCount.js";
import type { Shortfall } from "../shared/treasuryReceive.js";

/** The docs section that says how the install's settings add an EVM network. */
export const addNetworkLink = (docs: string = DEFAULT_DOCS_URL) => `${docs}/operate/connect/evm-nodes#add-a-network`;

export type Mark = { word: string; tone: "good" | "warn" | "bad" | "ok"; quiet: string };

// A word only for the exception, worst first; short of a payout sits between a failure and a slow scanner.
export function networkMark(status: NetworkStatus | null, short: boolean): Mark | null {
  if (!status) return null;
  if (status.tone === "negative") return { word: status.label, tone: "bad", quiet: "" };
  if (short) return { word: "Short", tone: "warn", quiet: "" };
  if (status.tone === "warning" || status.label === "Not running")
    return { word: status.label, tone: "warn", quiet: "" };
  return { word: "", tone: "ok", quiet: status.label };
}

/** "6", the count a deposit waits for; unknown is a dash. */
export function confirmationsText(rule: ConfirmationRule | null | undefined): string {
  return rule?.required_confirmation_count == null ? "—" : String(rule.required_confirmation_count);
}

export function scannerText(checkpoint: ChainRow | undefined, now: number): string {
  if (!checkpoint) return "Not running";
  if (checkpoint.halted_at) return "Halted";
  const state = chainScannerState(checkpoint, now);
  if (state === "Waiting") return "Never scanned";
  if (state === "Stalled") return "Stalled";
  const behind = blocksBehind(checkpoint);
  return behind ? `${behind.charAt(0).toUpperCase()}${behind.slice(1)}` : "At head";
}

/** The last block the scanner read: the one before its next. */
export function lastBlock(checkpoint: ChainRow | undefined): string {
  const next = String(checkpoint?.next_position ?? "");
  return /^\d+$/.test(next) && BigInt(next) > 0n ? chainPosition(String(BigInt(next) - 1n)) : "—";
}

export const holding = (amount: string | null | undefined, symbol: string): string => {
  if (amount === null || amount === undefined) return "—";
  const shown = formatAssetAmount(amount);
  return shown.text === "-" ? "—" : `${shown.text}${shown.truncated ? "…" : ""} ${symbol}`;
};

/** A day's change in an asset's own units, exact and signed ("+12.5 USDT", "−3 USDT"). */
export function signedHolding(amount: string, previous: string, symbol: string): string {
  const change = addExactDecimals(amount, multiplyExactDecimals(previous, "-1"));
  return `${isNonZeroExactDecimal(change) && !isPositiveExactDecimal(change) ? "−" : "+"}${holding(change.replace(/^-/, ""), symbol)}`;
}

/** note: the mark beside a dollar total that leaves an unpriced coin out or counts a one-source price (Home's totalNote). */
export type NetworkHero = { total: string; deposits: string; helper: string; note: string; single: boolean };

// One asset: its own units. Several: dollars, as Home counts them; an asset with no price stays out, and the mark says so.
export function networkHero(custody: TreasuryNetwork | null, rows: HomeRow[], testnet: boolean): NetworkHero {
  const assets = custody?.assets ?? [];
  if (assets.length === 1) {
    const [asset] = assets;
    const shown = shownOnChain(asset);
    return {
      total: holding(shown.amount, asset.symbol),
      deposits: holding(asset.custody?.deposits, asset.symbol),
      helper: [shown.verifying ? "Verifying" : "", stakedText(asset)?.text ?? ""].filter(Boolean).join(" · "),
      note: "",
      single: true,
    };
  }
  const hero = homeHero(rows);
  return { total: hero.total, deposits: hero.deposits, helper: "", note: totalNote(hero, testnet), single: false };
}

/** An asset's row in the Assets table: on chain, the ledger's figure only where it differs, and the rest as one note. */
export type AssetFigures = { onChain: string; ledger: string; note: string; warn: boolean };

export function assetFigures(asset: TreasuryAsset, notes: { text: string; warn: boolean }[]): AssetFigures {
  const { amount: onChain, verifying } = shownOnChain(asset);
  if (verifying) notes = [{ text: "Verifying.", warn: false }, ...notes];
  const confirmed = asset.ledger?.confirmed;
  let differs = false;
  try {
    differs = onChain != null && confirmed != null && isNonZeroExactDecimal(subtract(onChain, confirmed));
  } catch {
    /* an unreadable figure is no difference to show */
  }
  return {
    onChain: holding(onChain, asset.symbol),
    ledger: differs ? holding(confirmed, asset.symbol) : "",
    note: notes.map((note) => note.text).join(" "),
    warn: notes.some((note) => note.warn),
  };
}

export type NetworkLine = {
  key: string;
  what: string;
  short: string;
  detail: string;
  href: string;
  tone: "warn" | "bad";
  /** Where Top up leads; null asks an admin instead. Only a shortfall has it. */
  topUp?: string | null;
  count?: { asset: TreasuryAsset; offer: CountOffer };
  /** A transaction the scanner cannot read and a person may skip. */
  skip?: UnreadableTransaction;
};

export type AttentionInput = {
  adminUser: unknown;
  checkpoint: ChainRow | undefined;
  history: ChainRow | undefined;
  /** What this network's scanner cannot read and waits on. */
  unreadable: UnreadableTransaction[];
  shortfalls: Shortfall[];
  /** Queued payouts of this network, oldest first: a single waiting payout links to its page. */
  queued: { id: string; chain_asset_id: string }[];
  canTopUp: boolean;
  coinOf: (assetId: string) => string | undefined;
  custody: TreasuryNetwork | null;
  sweep: SweepState | null;
  /** A payout's or a sweep's cases that wait for a person. */
  openCases: number;
  /** Set-aside items of customer addresses whose key derives another address (KEY_MISMATCH), one per address and asset. */
  keyMismatches: { chain_asset_id: string | null }[];
  symbolOf: (assetId: string) => string;
  hrefs: {
    payout: (id: string) => string;
    payouts: string;
    cases: (tab: string) => string;
    /** The explorer's page of a transaction; "" without one. */
    transaction: (hash: string) => string;
  };
};

// The sweep lanes' code for a customer address whose key derives another address.
export const KEY_MISMATCH = "deposit_key_mismatch";

const many = (count: number, one: string, more: string) => (count === 1 ? one : `${count} ${more}`);

// What needs a person here, worst first, each with at most one action.
export function attentionLines(input: AttentionInput): NetworkLine[] {
  const lines: NetworkLine[] = [];
  const point = input.checkpoint;
  if (point?.halted_at) {
    lines.push({
      key: "halted",
      what: "Scanner halted",
      short: "",
      detail: `Block ${chainPosition(point.next_position)}`,
      href: "",
      tone: "bad",
    });
  }
  for (const item of input.unreadable) {
    lines.push({
      key: `unreadable:${item.block}:${item.transaction}`,
      what: `Cannot read a transaction in block ${chainPosition(item.position)}`,
      short: "",
      detail:
        item.ours === null
          ? "The node does not show for sure who sent it, so look before you skip"
          : item.ours
            ? "One of your own addresses made this transaction, so it cannot be skipped"
            : "",
      href: input.hrefs.transaction(item.transaction),
      tone: "bad",
      skip: item.ours ? undefined : item,
    });
  }
  // One the network cannot prove is no alarm: the first Count sets its starting balance.
  if (input.history?.status === "failed" && input.history.failure_code !== HISTORY_UNCERTIFIABLE) {
    lines.push({
      key: "history",
      what: "Treasury history failed",
      short: "",
      detail: String(input.history.failure_message ?? ""),
      href: "",
      tone: "bad",
    });
  }
  for (const item of input.shortfalls) {
    const queued = input.queued.filter((payout) => payout.chain_asset_id === item.asset_id);
    const coin = input.coinOf(item.asset_id);
    lines.push({
      key: `short:${item.asset_id}`,
      what: many(item.queued_count, "Payout waiting", "payouts waiting"),
      short: `${holding(item.shortfall, item.symbol)} short`,
      detail: "",
      href: item.queued_count === 1 && queued.length === 1 ? input.hrefs.payout(queued[0].id) : input.hrefs.payouts,
      tone: "warn",
      topUp: input.canTopUp
        ? `/receive?${coin ? `coin=${encodeURIComponent(coin)}&` : ""}network=${encodeURIComponent(item.network_id)}`
        : null,
    });
  }
  // Its switch refuses to go off under payouts; this one was off before they were turned on.
  if (input.sweep?.payouts_need_auto_sweep && !input.sweep.auto_sweep) {
    lines.push({
      key: "auto-sweep",
      what: "Auto sweep is off",
      short: "",
      detail: "Payouts spend the treasury, so deposits must reach it",
      href: "",
      tone: "warn",
    });
  }
  for (const asset of input.custody?.assets ?? []) {
    const offer = countOffer(input.adminUser, asset);
    const gap = gapLine(asset);
    if (asset.gap_state === "negative") {
      lines.push({
        key: `gap:${asset.asset_id}`,
        what: "Ledger counts more",
        short: holding(asset.gap?.replace(/^-/, ""), asset.symbol),
        detail: "",
        href: "",
        tone: "bad",
      });
    } else if (asset.gap_state === "countable") {
      lines.push({
        key: `gap:${asset.asset_id}`,
        what: "Not counted",
        short: holding(asset.gap, asset.symbol),
        detail: "",
        href: "",
        tone: "warn",
        count: { asset, offer },
      });
    } else if (asset.gap_state === "none" && asset.funding?.reason === "needs_count") {
      lines.push({
        key: `start:${asset.asset_id}`,
        what: "Counting not started",
        short: "",
        detail: asset.symbol,
        href: "",
        tone: "warn",
        count: { asset, offer },
      });
    } else if (gap && gap.tone === "warning") {
      lines.push({
        key: `gap:${asset.asset_id}`,
        what: gap.text,
        short: "",
        detail: asset.symbol,
        href: "",
        tone: "warn",
      });
    }
    if (asset.transfer_refusal) {
      lines.push({
        key: `refused:${asset.asset_id}`,
        what: `${asset.symbol} payouts refused`,
        short: "",
        detail: "",
        href: "",
        tone: "warn",
      });
    }
  }
  // One plain line per asset: its sweep waits for the seed that derives these addresses.
  const mismatched = Map.groupBy(input.keyMismatches, (item) => item.chain_asset_id ?? "");
  for (const [assetId, items] of mismatched) {
    lines.push({
      key: `key:${assetId}`,
      what: `${input.symbolOf(assetId) || "An asset"} not swept`,
      short: "",
      detail: many(items.length, "A customer key derives another address", "customer keys derive other addresses"),
      href: "",
      tone: "bad",
    });
  }
  if (input.openCases > 0) {
    lines.push({
      key: "cases",
      what: many(input.openCases, "Open case", "open cases"),
      short: "",
      detail: "",
      href: input.hrefs.cases("outgoing"),
      tone: "warn",
    });
  }
  return lines;
}

const subtract = (left: string, right: string) => addExactDecimals(left, multiplyExactDecimals(right, "-1"));

// Customer addresses' money, per asset whose total reaches its minimum: dust under it never sweeps.
// shortcut: the minimum is per address on account chains, so a total over it can still be all dust; exact for
// Bitcoin's run total. Upgrade with a per-address read in the backend's sweep state.
export function sweepWaiting(sweep: SweepState | null, custody: TreasuryNetwork | null, rows: HomeRow[]): string {
  const waiting: { symbol: string; amount: string; price: string | null }[] = [];
  for (const asset of sweep?.assets ?? []) {
    const minimum = asset.minimum_sweep_amount;
    const deposits = custody?.assets.find((entry) => entry.asset_id === asset.id)?.custody?.deposits;
    if (minimum === null || !isPositiveExactDecimal(deposits) || isPositiveExactDecimal(subtract(minimum, deposits!)))
      continue;
    waiting.push({
      symbol: asset.symbol,
      amount: deposits!,
      price: rows.find((row) => row.key === asset.id)?.price ?? null,
    });
  }
  if (waiting.length === 0) return "";
  if (waiting.length === 1) return holding(waiting[0].amount, waiting[0].symbol);
  if (waiting.some((entry) => entry.price === null)) return `${waiting.length} assets`;
  return usdText(
    waiting.reduce((sum, entry) => addExactDecimals(sum, multiplyExactDecimals(entry.amount, entry.price!)), "0"),
  );
}

// A minimum is what the lane sweeps by: never "On" without one.
export function sweepingText(sweep: SweepState | null): string {
  if (!sweep) return "—";
  if (!sweep.lane_enabled) return "Not running";
  if (!sweep.auto_sweep) return "Off";
  return sweep.assets.some((asset) => asset.minimum_sweep_amount !== null) ? "On" : "No minimum";
}

/** "Last sweep 4 d ago", or "Never swept". */
export function lastSweepText(at: string | null | undefined, now: number): string {
  const ago = at ? agoText(at, now) : "";
  return ago ? `Last sweep ${ago}` : "Never swept";
}
