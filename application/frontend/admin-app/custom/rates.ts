import { formatAssetAmount, type FormattedAmount } from "./exactDecimal.js";

export type RateStatus = "fresh" | "degraded" | "disputed" | "stale" | "unavailable";

export type Rate = {
  coin_id: string;
  coin_code: string;
  quote_currency: "USD";
  price: string | null;
  status: RateStatus;
  source_count: number;
  sources: string[];
  as_of: string | null;
  expires_at: string | null;
  usable_for_quote: boolean;
  observations: Array<{
    coin_code: string;
    provider: string;
    instrument: string;
    quote_currency: string;
    price: string;
    source_updated_at: string | null;
    received_at: string;
  }>;
};

/**
 * One mapped (coin, provider) pair and whether its evidence is currently
 * admitted. The backend decides this — on its own when a venue disagrees with
 * its peers, or because an operator said so — and reports the evidence it used.
 * Nothing here is recomputed in the browser: this console displays the
 * decision, it does not make one.
 *
 * `observed_price`, `peer_median` and `deviation_bps` are null for a pair that
 * has never been disabled. `changed_by` is "collector" when the system
 * disabled the pair, or an operator identity when a person did.
 */
export type RateSource = {
  coin_code: string;
  provider: string;
  enabled: boolean;
  reason: string | null;
  detail: string | null;
  /** Decimal strings, never Numbers: these are prices. */
  observed_price: string | null;
  peer_median: string | null;
  deviation_bps: number | null;
  changed_at: string | null;
  changed_by: string | null;
};

export type RatesResponse = {
  data: Rate[];
  providers: Array<{
    provider: string;
    last_attempt_at: string | null;
    last_success_at: string | null;
    next_poll_at: string | null;
    last_error_code: string;
    consecutive_failures: number;
  }>;
  sources: RateSource[];
  collection_enabled: boolean;
  quote_currency: "USD";
};

// A snapshot must stop appearing eligible even if refresh fails or the tab stays open.
export function referenceState(rate: Rate, now: number): { status: RateStatus; eligible: boolean } {
  const unexpired = rate.expires_at !== null && Date.parse(rate.expires_at) > now;
  const status = (rate.status === "fresh" || rate.status === "degraded") && !unexpired
    ? "stale"
    : rate.status;
  return { status, eligible: status === "fresh" && rate.usable_for_quote && unexpired };
}

/** A price for the screen, or nothing to show. Parsed with BigInt, never Number. */
function amount(value: string | null | undefined): FormattedAmount | null {
  return value === null || value === undefined || value === "" ? null : formatAssetAmount(value);
}

const pairKey = (coin: string, provider: string) => `${coin} ${provider}`;

export type SourceRow = RateSource & {
  /**
   * What this source reports right now. A disabled source keeps being polled
   * and keeps being observed, and that current price is what an operator needs
   * in order to judge whether to re-admit it.
   */
  reporting: FormattedAmount | null;
  /** Source time of that observation; null when the provider does not state one. */
  reporting_at: string | null;
  /** The evidence behind the last state change, formatted for display. */
  observed: FormattedAmount | null;
  median: FormattedAmount | null;
};

/**
 * Every mapped pair joined to its latest observation, disabled pairs first: a
 * source that stopped counting is why an operator opens this screen. Receipt
 * time is deliberately not folded in, because it says when bytes arrived and
 * not when the price was made; the observations section states the two apart.
 */
export function sourceRows(snapshot: Pick<RatesResponse, "data" | "sources">): SourceRow[] {
  const observed = new Map<string, Rate["observations"][number]>();
  for (const rate of snapshot.data ?? []) {
    for (const observation of rate.observations ?? []) {
      observed.set(pairKey(rate.coin_code, observation.provider), observation);
    }
  }
  const rows = (Array.isArray(snapshot.sources) ? snapshot.sources : []).map((source) => {
    const observation = observed.get(pairKey(source.coin_code, source.provider));
    return {
      ...source,
      reporting: amount(observation?.price),
      reporting_at: observation?.source_updated_at ?? null,
      observed: amount(source.observed_price),
      median: amount(source.peer_median),
    };
  });
  return rows.sort(
    (a, b) =>
      Number(a.enabled) - Number(b.enabled) ||
      a.coin_code.localeCompare(b.coin_code) ||
      a.provider.localeCompare(b.provider),
  );
}

/**
 * What one cell of the source grid says about a (coin, provider) pair.
 *
 * `unmapped` is a pair the backend never lists — that coin has no market on
 * that venue, which a flat list of mapped pairs cannot show at all. `silent`
 * is mapped and admitted but reporting nothing: the early sign that a provider
 * has broken, and in a flat list indistinguishable from a healthy source.
 * Exclusion outranks silence, because an excluded pair contributes nothing
 * whether or not it is still quoting.
 */
export type SourceState = "unmapped" | "excluded" | "silent" | "counting";

export function sourceState(source: SourceRow | null | undefined): SourceState {
  if (!source) return "unmapped";
  if (!source.enabled) return "excluded";
  return source.reporting === null ? "silent" : "counting";
}

/**
 * The mapped pairs arranged as coins down the side and providers across the
 * top. Both axes are alphabetical and are taken from the pairs themselves, so
 * a provider that maps nothing occupies no column. A null cell is a pair the
 * backend does not map. The counts come from the same cells the grid draws, so
 * the summary above the grid cannot disagree with the grid below it.
 */
export type SourceGrid = {
  providers: string[];
  coins: Array<{ coin_code: string; cells: Array<SourceRow | null> }>;
  mapped: number;
  excluded: number;
  silent: number;
};

export function sourceGrid(rows: SourceRow[]): SourceGrid {
  const mapped = new Map(rows.map((row) => [pairKey(row.coin_code, row.provider), row]));
  const providers = [...new Set(rows.map((row) => row.provider))].sort();
  const coins = [...new Set(rows.map((row) => row.coin_code))].sort();
  const states = [...mapped.values()].map(sourceState);
  return {
    providers,
    coins: coins.map((coin_code) => ({
      coin_code,
      cells: providers.map((provider) => mapped.get(pairKey(coin_code, provider)) ?? null),
    })),
    mapped: mapped.size,
    excluded: states.filter((state) => state === "excluded").length,
    silent: states.filter((state) => state === "silent").length,
  };
}

/**
 * Folds in the state the BACKEND confirmed, never the state the operator asked
 * for. A response that is not a source entry, such as an error body, an empty
 * 200 or a proxy's HTML, throws: the caller then reports a failure and the row
 * keeps showing what it showed before.
 */
export function applyConfirmedSource(
  sources: RateSource[] | undefined,
  body: unknown,
): RateSource[] {
  const entry = body as RateSource | null;
  if (
    !entry ||
    typeof entry !== "object" ||
    typeof entry.coin_code !== "string" ||
    typeof entry.provider !== "string" ||
    typeof entry.enabled !== "boolean"
  ) {
    throw new Error("The backend did not confirm the change.");
  }
  const current = Array.isArray(sources) ? sources : [];
  const at = current.findIndex(
    (source) => source.coin_code === entry.coin_code && source.provider === entry.provider,
  );
  return at < 0
    ? [...current, entry]
    : current.map((source, index) => (index === at ? entry : source));
}
