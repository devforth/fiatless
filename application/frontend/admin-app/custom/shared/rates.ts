import { canonicalExactDecimal } from "./exactDecimal.js";
import { formatConsoleDateTime } from "./consoleDate.js";
import { RATE_PROVIDERS } from "./rateSources.js";

export type RateStatus = "fresh" | "degraded" | "disputed" | "stale" | "unavailable";

// A coin's USD rate as GET /admin/api/rates gives it (src/api/publicApi.ts); assets join it by their coin's code.
export type Rate = {
  coin_code: string;
  price: string | null;
  status: RateStatus;
  as_of: string | null;
  expires_at: string | null;
  usable_for_quote: boolean;
};

export type RatesResponse = { data: Rate[]; quote_currency: "USD" };

// A snapshot must stop appearing eligible even if refresh fails or the tab stays open.
export function referenceState(rate: Rate, now: number): { status: RateStatus; eligible: boolean } {
  const unexpired = rate.expires_at !== null && Date.parse(rate.expires_at) > now;
  const status = (rate.status === "fresh" || rate.status === "degraded") && !unexpired ? "stale" : rate.status;
  return { status, eligible: status === "fresh" && rate.usable_for_quote && unexpired };
}

// ---- The Prices and Assets pages: GET /admin/api/rates/sources, read from the rate tables ----

export type PriceCoin = { code: string; symbol: string; name: string };

/** A coin's mapped source: its state (the backend's decision, never recomputed) and its latest observation. */
export type PriceSource = {
  coin_code: string;
  provider: string;
  instrument: string;
  enabled: boolean;
  reason: string | null;
  /** Decimal strings, never Numbers: these are prices. */
  observed_price: string | null;
  peer_median: string | null;
  /** The fresh sources that median was taken over, this one included. */
  peer_count: number | null;
  deviation_bps: number | null;
  /** Since when a suspended source's price has stayed near its peers; it returns RECOVERY_MS after. */
  recovering_since: string | null;
  changed_at: string | null;
  changed_by: string | null;
  price: string | null;
  source_updated_at: string | null;
  received_at: string | null;
};

export type SourcesResponse = {
  coins: PriceCoin[];
  sources: PriceSource[];
  providers: { provider: string; next_poll_at: string | null }[];
  collecting: boolean;
};

// RATES_MAX_AGE is at most 5 minutes (rates.Policy.Validate), so an older answer counts under any setting.
export const SOURCE_MAX_AGE_MS = 5 * 60_000;

// rates.RecoveryCooldown: how long a suspended source's price stays near its peers before it counts again.
export const RECOVERY_MS = 30 * 60_000;

export type SourceMark = "counting" | "excluded" | "silent" | "none";

/** none: no market mapped; excluded outranks silent; silent: mapped but no recent answer. */
export function sourceMark(source: PriceSource | undefined, now: number): SourceMark {
  if (!source) return "none";
  if (!source.enabled) return "excluded";
  const at = Date.parse(source.source_updated_at ?? source.received_at ?? "");
  return source.price !== null && now - at < SOURCE_MAX_AGE_MS ? "counting" : "silent";
}

export function countingSources(sources: readonly PriceSource[], coinCode: string, now: number): number {
  return sources.filter((source) => source.coin_code === coinCode && sourceMark(source, now) === "counting").length;
}

/** A price as S writes it: two decimals from $10, four below, cut and never rounded up. */
export function priceText(value: string | null | undefined): string {
  let exact: string;
  try {
    exact = canonicalExactDecimal(value);
  } catch {
    return "—";
  }
  if (exact.startsWith("-")) return "—";
  const [whole, fraction = ""] = exact.split(".");
  const places = whole.length > 1 ? 2 : 4;
  const shown = fraction.slice(0, places).padEnd(places, "0");
  if (whole === "0" && exact !== "0" && /^0+$/.test(shown)) return `< $0.${"0".repeat(places - 1)}1`;
  return `$${whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",")}.${shown}`;
}

/** The coin's USD price while it values balances (fresh or degraded, unexpired); null otherwise. */
export function currentPrice(rate: Rate | undefined, now: number): string | null {
  if (!rate || rate.price === null) return null;
  const status = referenceState(rate, now).status;
  return status === "fresh" || status === "degraded" ? rate.price : null;
}

function spanText(ms: number): string {
  const seconds = Math.max(0, Math.floor(ms / 1000));
  if (seconds < 60) return `${seconds} s`;
  const minutes = Math.floor(seconds / 60);
  return minutes < 60
    ? `${minutes} min`
    : minutes < 1440
      ? `${Math.floor(minutes / 60)} h`
      : `${Math.floor(minutes / 1440)} d`;
}

export function sinceText(at: string | null | undefined, now: number): string {
  const then = Date.parse(at ?? "");
  return Number.isFinite(then) ? `${spanText(now - then)} ago` : "—";
}

export function untilText(at: string | null | undefined, now: number): string {
  const then = Date.parse(at ?? "");
  if (!Number.isFinite(then)) return "—";
  return then > now ? `in ${spanText(then - now + 999)}` : "Due";
}

const RATE_WORDS: Record<RateStatus, string> = {
  fresh: "",
  degraded: "Degraded",
  disputed: "Disputed",
  stale: "Stale",
  unavailable: "No price",
};

export const providerName = (provider: string) =>
  RATE_PROVIDERS.find((entry) => entry.name === provider)?.label.split(" — ")[0] ?? provider;

/** A coin's name only where it says more than its symbol. */
export const coinName = (coin: { symbol: string; name: string }) =>
  coin.name.trim().toLowerCase() === coin.symbol.trim().toLowerCase() ? "" : coin.name;

export type PriceRow = {
  code: string;
  symbol: string;
  name: string;
  status: RateStatus;
  word: string;
  sources: number;
  price: string;
  exact: string;
  updated: string;
};

/** A stale coin's last price: the newest trade any of its counting-eligible sources reported, and when. */
function lastPrice(sources: readonly PriceSource[], coinCode: string): { price: string; at: string } | null {
  let last: { price: string; at: string } | null = null;
  for (const source of sources) {
    const at = source.source_updated_at ?? source.received_at;
    if (source.coin_code !== coinCode || !source.enabled || source.price === null || !at) continue;
    if (last === null || Date.parse(at) > Date.parse(last.at)) last = { price: source.price, at };
  }
  return last;
}

/** The USD prices table: the backend's price and status, the sources counting now, by symbol. A coin gone stale shows
 *  its last price and how old it is under the Stale word, never a blank; a disputed one shows nothing. Only the coins
 *  the backend quotes (an asset on a network that runs here) are listed: no "No price" row for one that never runs. */
export function priceRows(answer: SourcesResponse, rates: readonly Rate[], now: number): PriceRow[] {
  const quoted = answer.coins.filter((coin) => rates.some((entry) => entry.coin_code === coin.code));
  return quoted
    .sort((a, b) => a.symbol.localeCompare(b.symbol) || a.code.localeCompare(b.code))
    .map((coin) => {
      const rate = rates.find((entry) => entry.coin_code === coin.code);
      const status = rate ? referenceState(rate, now).status : "unavailable";
      const price = currentPrice(rate, now);
      const last = price === null && status === "stale" ? lastPrice(answer.sources, coin.code) : null;
      return {
        code: coin.code,
        symbol: coin.symbol,
        name: coinName(coin),
        status,
        word: RATE_WORDS[status],
        sources: countingSources(answer.sources, coin.code, now),
        price: price !== null ? priceText(price) : last ? priceText(last.price) : "—",
        exact: price ?? last?.price ?? "",
        updated: price !== null ? sinceText(rate?.as_of, now) : last ? sinceText(last.at, now) : "—",
      };
    });
}

/** Pairs that count for nothing until a person enables them, by coin then provider. */
export function excludedPairs(
  answer: SourcesResponse,
): { code: string; symbol: string; provider: string; what: string }[] {
  const symbol = (code: string) => answer.coins.find((coin) => coin.code === code)?.symbol ?? code.toUpperCase();
  return answer.sources
    .filter((source) => !source.enabled)
    .map((source) => ({
      code: source.coin_code,
      symbol: symbol(source.coin_code),
      provider: source.provider,
      what: `${symbol(source.coin_code)} on ${providerName(source.provider)}`,
    }))
    .sort((a, b) => a.symbol.localeCompare(b.symbol) || a.provider.localeCompare(b.provider));
}

const REASONS: Record<string, string> = { outlier: "Far from its peers" };

export type SourceLine = {
  provider: string;
  name: string;
  mark: SourceMark;
  source: PriceSource | undefined;
  price: string;
  updated: string;
  facts: { k: string; v: string }[];
};

/** One coin's sources, every provider in its fixed order; an excluded source is still polled and keeps reporting. */
export function sourceLines(answer: SourcesResponse, coinCode: string, now: number): SourceLine[] {
  return RATE_PROVIDERS.map(({ name: provider }) => {
    const source = answer.sources.find((entry) => entry.coin_code === coinCode && entry.provider === provider);
    const mark = sourceMark(source, now);
    const reports = source?.price != null && (mark === "counting" || mark === "excluded");
    const facts: { k: string; v: string }[] = [];
    if (!source) facts.push({ k: "Market", v: "Not listed" });
    else if (mark === "excluded") {
      facts.push({ k: "Reason", v: REASONS[source.reason ?? ""] ?? source.reason ?? "—" });
      if (source.peer_median !== null) {
        facts.push({
          k: "Peers",
          v: `${priceText(source.peer_median)}${source.peer_count === null ? "" : `, median of ${source.peer_count}`}`,
        });
      }
      if (source.deviation_bps !== null) facts.push({ k: "Off by", v: `${source.deviation_bps} bps` });
      // Owner-visible: the collector returns it by itself unless the price strays again.
      if (source.recovering_since) {
        facts.push({
          k: "Returns",
          v: untilText(new Date(Date.parse(source.recovering_since) + RECOVERY_MS).toISOString(), now),
        });
      }
      facts.push(
        { k: "Changed", v: formatConsoleDateTime(source.changed_at) || "—" },
        { k: "By", v: source.changed_by === "collector" ? "System" : source.changed_by ? "Operator" : "—" },
      );
    } else {
      const poll = answer.providers.find((entry) => entry.provider === provider)?.next_poll_at;
      facts.push(
        { k: "Market", v: source.instrument },
        { k: "Last answer", v: source.received_at ? sinceText(source.received_at, now) : "Never" },
        { k: "Next poll", v: untilText(poll, now) },
      );
    }
    return {
      provider,
      name: providerName(provider),
      mark,
      source,
      facts,
      price: reports ? priceText(source.price) : "—",
      updated: reports ? sinceText(source.source_updated_at ?? source.received_at, now) : "—",
    };
  });
}
