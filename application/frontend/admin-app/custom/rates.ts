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

// The backend's decision, displayed and never recomputed here. changed_by is "collector" or the operator who acted.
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

function amount(value: string | null | undefined): FormattedAmount | null {
  return value === null || value === undefined || value === "" ? null : formatAssetAmount(value);
}

const pairKey = (coin: string, provider: string) => `${coin} ${provider}`;

export type SourceRow = RateSource & {
  /** What the source reports now: a disabled source is still polled, and re-admission is judged on this. */
  reporting: FormattedAmount | null;
  /** Source time of that observation; null when the provider does not state one. */
  reporting_at: string | null;
  observed: FormattedAmount | null;
  median: FormattedAmount | null;
};

// Disabled pairs first. Receipt time is left out on purpose: it says when bytes arrived, not when the price was made.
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

// unmapped: no market on that venue; silent: admitted but reporting nothing. Excluded outranks silent.
export type SourceState = "unmapped" | "excluded" | "silent" | "counting";

export function sourceState(source: SourceRow | null | undefined): SourceState {
  if (!source) return "unmapped";
  if (!source.enabled) return "excluded";
  return source.reporting === null ? "silent" : "counting";
}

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

// Applies only what the backend confirmed, never what was asked; anything else throws and the row stays as it was.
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
