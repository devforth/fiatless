// Home's money rows. Amounts stay exact-decimal strings; an unread figure is null, never "0".

import { networkTitle } from "./chainHue.js";
import type { ConsoleTone } from "./consoleTone.js";
import { formatConsoleDateTime } from "./consoleDate.js";
import {
  addExactDecimals,
  formatAssetAmount,
  isNonZeroExactDecimal,
  isPositiveExactDecimal,
  multiplyExactDecimals,
  USD_DECIMALS,
} from "./exactDecimal.js";
import { currentPrice, referenceState, type Rate } from "./rates.js";
import { readModeLine, type ReadMode } from "./readModes.js";
import { sweepMark } from "./sweeps.js";
import { gapLine, refusalLine, shownOnChain, stakedText, type GapLine, type TreasuryNetwork } from "./treasuryCount.js";
import type { Shortfall } from "./treasuryReceive.js";

/** A row of /overview/treasury: it names the network and the asset's coin. */
export type TreasuryRow = {
  blockchain_id: string;
  chain_name: string;
  network?: string | null;
  chain_asset_id: string | null;
  coin_code: string | null;
};
export type ArrivingRow = { blockchain_id: string; chain_asset_id: string; symbol: string | null; amount: string };
/** The console's asset catalog: names assets the treasury has never held. */
export type AssetInfo = { id: string; symbol?: string; coin_id?: string; coin_code?: string };
export type Checkpoint = {
  blockchain_id?: string;
  last_successful_scan_at: string | null;
  scanner_lag: string | null;
  scanner_stale: boolean | null;
  halted_at: string | null;
  failing: boolean | null;
};

export type HomeRow = {
  key: string;
  symbol: string;
  network: string;
  networkId: string;
  /** The chain's name ("Bitcoin"), for its dot, and the network as people say it ("Bitcoin Signet"). */
  chain: string;
  title: string;
  /** The USD price it is valued at, exact: fresh, or degraded from one source; null when the asset has none. */
  price: string | null;
  /** That price comes from a single source: counted, and named by the mark beside the total. */
  single: boolean;
  /** What the deposit addresses hold at the treasury's reading. */
  deposits: string | null;
  /** On chain at our addresses: the treasury's reading and what the deposit addresses hold at its block, or past it. */
  onChain: string | null;
  /** onChain counts confirmed movements a reading has not yet verified. */
  verifying: boolean;
  /** A deposit address's history is still being read, so onChain may be off. */
  partial: boolean;
  usd: string | null;
  staked: ReturnType<typeof stakedText>;
  /** Why the asset's payouts are refused, and what lifts it. */
  refusal: string | null;
  arriving: string | null;
  gap: GapLine | null;
};

// One source is still a price: counted and named, where dropping it swung the total by whole coins.
function valuedPrice(rate: Rate | undefined, now: number): string | null {
  const price = currentPrice(rate, now);
  return price !== null && isPositiveExactDecimal(price) ? price : null;
}

const singleSource = (rate: Rate | undefined, now: number) =>
  rate !== undefined && valuedPrice(rate, now) !== null && referenceState(rate, now).status === "degraded";

function usdValue(amount: string | null, rate: Rate | undefined, now: number): string | null {
  const price = valuedPrice(rate, now);
  if (amount === null || price === null) return null;
  return formatAssetAmount(multiplyExactDecimals(amount, price), USD_DECIMALS).text;
}

export function homeBalanceRows(
  networks: TreasuryNetwork[],
  treasuries: TreasuryRow[],
  arriving: ArrivingRow[] | null,
  rates: Rate[],
  now: number,
  assets: AssetInfo[] = [],
): HomeRow[] {
  const labels = new Map<string, string>();
  const chains = new Map<string, string>();
  const titles = new Map<string, string>();
  const coins = new Map<string, string>();
  for (const row of treasuries) {
    if (!labels.has(row.blockchain_id))
      labels.set(row.blockchain_id, [row.chain_name, row.network].filter(Boolean).join(" "));
    if (!chains.has(row.blockchain_id)) chains.set(row.blockchain_id, row.chain_name);
    if (!titles.has(row.blockchain_id)) titles.set(row.blockchain_id, networkTitle(row.chain_name, row.network));
    if (row.chain_asset_id && row.coin_code) coins.set(row.chain_asset_id, row.coin_code);
  }
  const incoming = new Map((arriving ?? []).map((row) => [row.chain_asset_id, row]));
  const catalog = new Map(assets.map((asset) => [asset.id, asset]));
  const rateOf = (assetId: string) => {
    const coin = coins.get(assetId) ?? catalog.get(assetId)?.coin_code;
    return coin === undefined ? undefined : rates.find((entry) => entry.coin_code === coin);
  };
  const arrivingOf = (assetId: string) => (arriving === null ? null : (incoming.get(assetId)?.amount ?? "0"));

  const rows: HomeRow[] = [];
  const seen = new Set<string>();
  for (const network of networks) {
    for (const asset of network.assets) {
      seen.add(asset.asset_id);
      const { amount: onChain, verifying } = shownOnChain(asset);
      rows.push({
        key: asset.asset_id,
        symbol: asset.symbol || catalog.get(asset.asset_id)?.symbol || "—",
        network: labels.get(network.network_id) || network.name,
        networkId: network.network_id,
        chain: chains.get(network.network_id) || network.name,
        title: titles.get(network.network_id) || network.name,
        price: valuedPrice(rateOf(asset.asset_id), now),
        single: singleSource(rateOf(asset.asset_id), now),
        deposits: asset.custody?.deposits ?? null,
        onChain,
        verifying,
        partial: asset.custody !== null && asset.custody.deposits_complete === false,
        usd: usdValue(onChain, rateOf(asset.asset_id), now),
        staked: stakedText(asset),
        refusal: refusalLine(asset, formatConsoleDateTime),
        arriving: arrivingOf(asset.asset_id),
        gap: gapLine(asset),
      });
    }
  }
  // Money arriving for an asset the treasury read does not list still shows.
  for (const row of arriving ?? []) {
    if (seen.has(row.chain_asset_id)) continue;
    seen.add(row.chain_asset_id);
    rows.push({
      key: row.chain_asset_id,
      symbol: row.symbol || catalog.get(row.chain_asset_id)?.symbol || "—",
      network: labels.get(row.blockchain_id) ?? "",
      networkId: row.blockchain_id,
      chain: chains.get(row.blockchain_id) ?? "",
      title: titles.get(row.blockchain_id) ?? "",
      price: null,
      single: false,
      deposits: null,
      onChain: null,
      verifying: false,
      partial: false,
      usd: null,
      staked: null,
      refusal: null,
      arriving: row.amount,
      gap: null,
    });
  }
  return rows.sort((a, b) => a.network.localeCompare(b.network)); // stable: keeps native first within a network
}

// Halted, stale, failing, never scanned, or behind its node at all. The scanner's state, not the payout answer: the
// guard admits a lag under the confirmation count, and Ready carries its answer.
export function networksDelayed(checkpoints: Checkpoint[]): number {
  return checkpoints.filter(
    (point) =>
      Boolean(point.halted_at) ||
      point.scanner_stale !== false ||
      point.scanner_lag !== "0" ||
      !point.last_successful_scan_at ||
      point.failing !== false,
  ).length;
}

export function waited(since: string | null, now: number): string {
  return minutesText(since === null ? NaN : Math.floor((now - Date.parse(since)) / 60000));
}

export function minutesText(minutes: number): string {
  if (!Number.isFinite(minutes)) return "";
  if (minutes < 60) return `${Math.max(minutes, 0)} min`;
  if (minutes < 1440) return `${Math.floor(minutes / 60)} h`;
  return `${Math.floor(minutes / 1440)} d`;
}

// ---- The S Home: hero, networks, needs attention, latest ----

/** Dollars as S writes them: whole, never rounded up ("≈ $17,850"); a positive amount under a dollar is "< $1". */
export function usdText(value: string | null): string {
  if (value === null) return "—";
  const whole = formatAssetAmount(value, USD_DECIMALS).text.replace(/\.\d+$/, "");
  if (whole === "-") return "—";
  if (whole === "0" || whole.startsWith("<")) return isPositiveExactDecimal(value) ? "< $1" : "≈ $0";
  return `≈ $${whole}`;
}

/** The priced part's dollars (null when nothing is priced), the symbols held without a price and those priced from one
 *  source. */
function usdSum(
  rows: HomeRow[],
  amountOf: (row: HomeRow) => string | null,
): {
  total: string | null;
  unpriced: string[];
  single: string[];
} {
  let total: string | null = null;
  const unpriced = new Set<string>();
  const single = new Set<string>();
  for (const row of rows) {
    const amount = amountOf(row);
    if (amount === null || !isNonZeroExactDecimal(amount)) continue;
    if (row.price === null) unpriced.add(row.symbol);
    else {
      total = addExactDecimals(total ?? "0", multiplyExactDecimals(amount, row.price));
      if (row.single) single.add(row.symbol);
    }
  }
  return { total, unpriced: [...unpriced], single: [...single] };
}

export type Hero = { total: string; deposits: string; unpriced: string[]; single: string[] };

// Held money with no price at all has unknown dollars ("—"), never zero.
const dollars = (sum: ReturnType<typeof usdSum>) =>
  sum.total !== null ? usdText(sum.total) : sum.unpriced.length ? "—" : "≈ $0";

// Custody is the treasury and the deposit addresses; an unpriced asset stays out of every dollar figure and is named.
export function homeHero(rows: HomeRow[]): Hero {
  const read = rows.some((row) => row.onChain !== null);
  const custody = usdSum(rows, (row) => row.onChain);
  return {
    total: read ? dollars(custody) : "—",
    deposits: read ? dollars(usdSum(rows, (row) => row.deposits)) : "—",
    unpriced: custody.unpriced,
    single: custody.single,
  };
}

const named = (symbols: string[]) =>
  symbols.length === 1 ? symbols[0] : `${symbols.slice(0, -1).join(", ")} and ${symbols[symbols.length - 1]}`;

/** The mark beside a dollar total: the coins held with no price, left out of it, and those priced from one source,
 *  counted; "" when every one has a price from more than one. */
export function totalNote(hero: Pick<Hero, "unpriced" | "single">, testnet: boolean): string {
  const { unpriced, single } = hero;
  const said: string[] = [];
  if (unpriced.length) {
    const one = unpriced.length === 1;
    said.push(
      `${named(unpriced)} ${one ? "has" : "have"} no price, so ${one ? "its" : "their"} value is left out of the total.`,
    );
  }
  if (single.length) said.push(`${named(single)} ${single.length === 1 ? "is" : "are"} priced from one source.`);
  if (!said.length) return "";
  return (
    said.join(" ") + (testnet ? (unpriced.length ? " The rest is at mainnet prices." : " At mainnet prices.") : "")
  );
}

/** A row of GET /admin/api/holdings: one treasury asset's holding at the end of each day, or null when unprovable. */
export type Holding = {
  network_id: string;
  asset_id: string;
  // Its coin, whose daily closes value it.
  coin: string | null;
  provable: boolean;
  amounts: string[] | null;
};
/** A coin's close as GET /admin/api/holdings lists it: the UTC day and that day's last fresh USD price. */
export type CloseRow = { coin: string; day: string; price: string };
/** The close a day is valued at, and the day it is from: the day's own, or the last earlier one carried forward. */
export type DayClose = { price: string; day: string } | null;

/** Each coin's close for each of days: that day's own, else the last earlier one; null before its first. */
export function dayCloses(days: string[], rows: CloseRow[]): Map<string, DayClose[]> {
  const byCoin = new Map<string, CloseRow[]>();
  for (const row of rows) byCoin.set(row.coin, [...(byCoin.get(row.coin) ?? []), row]);
  const closes = new Map<string, DayClose[]>();
  for (const [coin, own] of byCoin) {
    const sorted = own.slice().sort((a, b) => a.day.localeCompare(b.day));
    closes.set(
      coin,
      days.map((day) => {
        const last = sorted.filter((close) => close.day <= day).at(-1);
        return last ? { price: last.price, day: last.day } : null;
      }),
    );
  }
  return closes;
}

/** A day of the treasury in dollars, and the oldest close it carried forward (null: every close is the day's own). */
export type TreasuryDay = { usd: number; from: string | null } | null;

// Each day's dollars at that day's close: never today's price for a past day. A network that cannot prove its history
// and an asset never closed are left out, as the total leaves an unpriced coin out; a day an asset held something before
// its first close is unknown (null).
export function treasuryDays(holdings: Holding[], days: string[], closes: Map<string, DayClose[]>): TreasuryDay[] {
  const valued = holdings.flatMap((entry) => {
    const coin = entry.coin ? closes.get(entry.coin) : undefined;
    return entry.provable && entry.amounts && coin?.some(Boolean) ? [{ amounts: entry.amounts, coin }] : [];
  });
  // Nothing it holds was ever closed, as while rates are off: its dollars are unknown, never a line at zero.
  if (!valued.length) return days.map(() => null);
  return days.map((day, at) => {
    let usd = 0;
    let from: string | null = null;
    for (const { amounts, coin } of valued) {
      const close = coin[at];
      if (!isNonZeroExactDecimal(amounts[at])) continue;
      if (!close) return null;
      usd += Number(multiplyExactDecimals(amounts[at], close.price));
      if (close.day !== day && (from === null || close.day < from)) from = close.day;
    }
    return { usd, from };
  });
}

/** What a chart draws: the days after the last unknown one, each with its dollars and the close it carried. */
export function pricedDays(days: string[], values: TreasuryDay[]) {
  const first = values.findLastIndex((value) => value === null) + 1;
  const known = values.slice(first) as NonNullable<TreasuryDay>[];
  return { days: days.slice(first), usd: known.map((value) => value.usd), from: known.map((value) => value.from) };
}

export type NetworkCard = {
  id: string;
  name: string;
  chain: string;
  value: string;
  word: "" | "Short" | "Halted" | "Stalled";
  tone: "ok" | "warn" | "bad";
  holds: string[];
  notes: { text: string; tone: ConsoleTone; title?: string }[];
};

const holding = (amount: string, symbol: string) => {
  const shown = formatAssetAmount(amount);
  return `${shown.text}${shown.truncated ? "…" : ""} ${symbol}`;
};

// A word only for the exception: halted, short of a payout, or a scanner that is not at the head.
export function networkCards(
  rows: HomeRow[],
  checkpoints: Checkpoint[],
  shortfalls: Shortfall[] | null,
): NetworkCard[] {
  const ids = [...new Set(rows.map((row) => row.networkId))];
  const cards = ids.map((id): NetworkCard => {
    const own = rows.filter((row) => row.networkId === id);
    const point = checkpoints.find((entry) => entry.blockchain_id === id);
    const halted = Boolean(point?.halted_at);
    const short = Boolean(shortfalls?.some((item) => item.network_id === id));
    const stalled = point === undefined || networksDelayed([point]) > 0;
    const read = own.filter((row) => row.onChain !== null);
    const usd = usdSum(own, (row) => row.onChain).total;
    const notes: NetworkCard["notes"] = [];
    for (const row of own) {
      if (row.staked) notes.push({ text: row.staked.text, tone: "neutral", title: row.staked.title });
      if (row.gap)
        notes.push({
          text: row.symbol === "—" || row.onChain !== null ? row.gap.text : `${row.symbol}: ${row.gap.text}`,
          tone: row.gap.tone,
          title: row.gap.exact ?? undefined,
        });
      if (row.refusal) notes.push({ text: row.refusal, tone: "warning" });
      if (row.verifying) notes.push({ text: `${row.symbol}: verifying`, tone: "neutral" });
      if (row.partial) notes.push({ text: `${row.symbol}: deposit history still being read`, tone: "neutral" });
    }
    return {
      id,
      name: own[0].title || own[0].network,
      chain: own[0].chain,
      value: usd !== null ? usdText(usd) : read.length ? holding(read[0].onChain!, read[0].symbol) : "—",
      word: halted ? "Halted" : short ? "Short" : stalled ? "Stalled" : "",
      tone: halted ? "bad" : short || stalled ? "warn" : "ok",
      holds: read.map((row) => holding(row.onChain!, row.symbol)),
      notes,
    };
  });
  // By the name shown, case aside: a byte order puts "BNB Smart Chain" before "Bitcoin".
  return cards.sort((a, b) => a.name.localeCompare(b.name, "en", { sensitivity: "base" }));
}

/** An asset's symbol from Home's rows, else the asset catalog: a payout line keeps its unit when balances are unread. */
export function assetSymbol(assetId: string, rows: HomeRow[], assets: AssetInfo[]): string {
  const read = rows.find((row) => row.key === assetId)?.symbol;
  return (read && read !== "—" ? read : assets.find((asset) => asset.id === assetId)?.symbol) ?? "";
}

/** A row of /overview/attention: a payout waiting over 30 minutes, or failed within a week. */
export type AttentionPayout = {
  id: string;
  blockchain_id: string;
  chain_asset_id: string;
  status: string;
  amount: string;
  chain_name: string | null;
  network: string | null;
  last_error?: string | null;
  symbol?: string | null;
};

export type HomeAttention = {
  key: string;
  what: string;
  short: string;
  detail: string;
  href: string;
  tone: "warn" | "bad";
  /** Where Top up leads, or null when the viewer cannot top up (then ask says who can). */
  topUp: string | null;
  ask: boolean;
};

/** The payouts waiting for an operator's approval, and when the oldest was requested. */
export type ApprovalWait = { waiting: number; oldest: string | null };

// The payouts to approve, one line linking to the list on To approve; then one line per asset the treasury cannot fund
// (its queued payouts), then each other payout that waits or failed.
export function attentionLines(input: {
  shortfalls: Shortfall[] | null;
  canTopUp: boolean;
  payouts: AttentionPayout[];
  approval?: ApprovalWait | null;
  now?: number;
  coinOf: (assetId: string) => string | undefined;
  symbolOf: (assetId: string) => string;
  payoutHref: (id: string) => string;
  payoutsHref: string;
  /** Networks read cheaply on a small node plan: one warning each, linking the docs. */
  readModes?: ReadMode[];
}): HomeAttention[] {
  const lines: HomeAttention[] = (input.readModes ?? []).map((mode) => {
    const line = readModeLine(mode);
    return {
      key: line.key,
      what: line.what,
      short: line.short,
      detail: line.detail,
      href: line.href,
      tone: "warn",
      topUp: null,
      ask: false,
    };
  });
  const approval = input.approval;
  if (approval && approval.waiting > 0) {
    const since = agoText(approval.oldest, input.now ?? Date.now());
    lines.push({
      key: "approval",
      what: approval.waiting === 1 ? "Payout to approve" : `${approval.waiting} payouts to approve`,
      short: "",
      detail: since ? `Oldest requested ${since}` : "",
      href: input.payoutsHref ? `${input.payoutsHref}?status=needs_approval` : "",
      tone: "warn",
      topUp: null,
      ask: false,
    });
  }
  const short = new Set((input.shortfalls ?? []).map((item) => item.asset_id));
  for (const item of input.shortfalls ?? []) {
    const queued = input.payouts.filter(
      (payout) => payout.status === "queued" && payout.chain_asset_id === item.asset_id,
    );
    const chain = queued[0]?.chain_name || item.symbol;
    const coin = input.coinOf(item.asset_id);
    lines.push({
      key: `short:${item.asset_id}`,
      what: item.queued_count === 1 ? `${chain} payout waiting` : `${item.queued_count} ${chain} payouts waiting`,
      short: `${holding(item.shortfall, item.symbol)} short`,
      detail: "",
      href: item.queued_count === 1 && queued.length === 1 ? input.payoutHref(queued[0].id) : input.payoutsHref,
      tone: "warn",
      topUp: input.canTopUp
        ? `/receive?${coin ? `coin=${encodeURIComponent(coin)}&` : ""}network=${encodeURIComponent(item.network_id)}`
        : null,
      ask: !input.canTopUp,
    });
  }
  for (const payout of input.payouts) {
    if (payout.status === "queued" && short.has(payout.chain_asset_id)) continue;
    lines.push({
      key: `payout:${payout.id}`,
      what: payout.status === "failed" ? "Payout failed" : "Payout waiting",
      short: "",
      detail: holding(payout.amount, payout.symbol || input.symbolOf(payout.chain_asset_id)).trim(),
      href: input.payoutHref(payout.id),
      tone: payout.status === "failed" ? "bad" : "warn",
      topUp: null,
      ask: false,
    });
  }
  return lines;
}

export type LatestKind = "payment" | "payout" | "sweep" | "treasury";
export type LatestItem = {
  id: string;
  network_id: string;
  chain_name: string | null;
  network: string | null;
  symbol: string | null;
  amount: string | null;
  state: string;
  waiting_for_funds?: boolean;
  at: string | null;
  /** The network's name when the caller already has it (a sweep read per network). */
  title?: string;
  /** A sweep's, as sweepMark words it. */
  sent?: boolean;
  failure_code?: string | null;
  waiting_code?: string | null;
};
export type LatestRow = {
  key: string;
  kind: LatestKind;
  type: string;
  network: string;
  chain: string;
  word: string;
  tone: "good" | "warn" | "bad" | "ok";
  icon: "check" | "clock" | "warning" | "cross" | "failed";
  amount: string;
  ago: string;
  /** The row's own page, or "" for a viewer who may not open it. */
  href: string;
};

const MOVED: Record<string, [string, LatestRow["tone"], LatestRow["icon"]]> = {
  detected: ["Confirming", "ok", "clock"],
  confirming: ["Confirming", "ok", "clock"],
  confirmed: ["Confirmed", "good", "check"],
  reverted: ["Reverted", "bad", "cross"],
};
const STATES: Record<Exclude<LatestKind, "sweep">, Record<string, [string, LatestRow["tone"], LatestRow["icon"]]>> = {
  payment: MOVED,
  payout: {
    needs_approval: ["To approve", "warn", "clock"],
    queued: ["Queued", "ok", "clock"],
    signing: ["Signing", "ok", "clock"],
    broadcast: ["Sent", "ok", "clock"],
    confirming: ["Confirming", "ok", "clock"],
    confirmed: ["Confirmed", "good", "check"],
    failed: ["Failed", "bad", "cross"],
  },
  treasury: MOVED,
};
const markOf = (kind: LatestKind, item: LatestItem): [string, LatestRow["tone"], LatestRow["icon"]] => {
  if (kind === "sweep") {
    const mark = sweepMark({
      status: item.state,
      sent: item.sent === true,
      failure_code: item.failure_code ?? null,
      waiting_code: item.waiting_code ?? null,
    });
    return [mark.word, mark.tone, mark.icon];
  }
  if (kind === "payout" && item.state === "queued" && item.waiting_for_funds)
    return ["Waiting for funds", "warn", "warning"];
  return STATES[kind][item.state] ?? [item.state, "ok", "clock"];
};
const TYPES: Record<LatestKind, string> = { payment: "Payment", payout: "Payout", sweep: "Sweep", treasury: "Top-up" };

export function agoText(at: string | null, now: number): string {
  const minutes = at === null ? NaN : Math.floor((now - Date.parse(at)) / 60000);
  if (!Number.isFinite(minutes)) return "";
  return minutes < 1 ? "just now" : `${minutesText(minutes)} ago`;
}

/**
 * Newest first across the kinds asked for, at most six; money in is signed +, money out −. The treasury's own movement in
 * is a Top-up, one out is Treasury. hrefOf names a row's page, "" for a viewer who may not open it.
 */
export function latestRows(
  items: { kind: LatestKind; item: LatestItem }[],
  now: number,
  hrefOf: (kind: LatestKind, item: LatestItem) => string = () => "",
): LatestRow[] {
  return [...items]
    .sort((a, b) => Date.parse(b.item.at ?? "") - Date.parse(a.item.at ?? "") || a.item.id.localeCompare(b.item.id))
    .slice(0, 6)
    .map(({ kind, item }) => {
      const [word, tone, icon] = markOf(kind, item);
      const out = kind === "payout" || (kind === "treasury" && (item.amount ?? "").startsWith("-"));
      const sign = kind === "sweep" ? "" : out ? "−" : "+";
      const amount =
        item.amount === null ? "" : `${sign}${holding(item.amount.replace(/^-/, ""), item.symbol ?? "").trim()}`;
      return {
        key: `${kind}:${item.id}`,
        kind,
        type: kind === "treasury" && out ? "Treasury" : TYPES[kind],
        network: item.title ?? networkTitle(item.chain_name, item.network),
        chain: item.chain_name ?? "",
        word,
        tone,
        icon,
        amount,
        ago: agoText(item.at, now),
        href: hrefOf(kind, item),
      };
    });
}
