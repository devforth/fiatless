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
