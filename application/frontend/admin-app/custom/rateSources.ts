/**
 * The providers POST /api/v1/coins accepts, each labelled with the instrument
 * shape its adapter fetches (internal/rates/providers.go). The label is
 * guidance, not a second validator: the backend checks with the collector's
 * own patterns and its refusal names the provider.
 */
export const RATE_PROVIDERS = [
  { name: "kraken", label: "Kraken — uppercase pair ending in USD", example: "XXBTZUSD" },
  { name: "bitfinex", label: "Bitfinex — t + symbol + USD", example: "tBTCUSD" },
  { name: "bitstamp", label: "Bitstamp — lowercase pair ending in usd", example: "btcusd" },
  { name: "gemini", label: "Gemini — lowercase pair ending in usd", example: "btcusd" },
  { name: "coinranking", label: "Coinranking — coin uuid", example: "Qwsogvtv82FCd" },
] as const;

/**
 * The `meta` value the create form submits: `{ rate_sources: { provider:
 * instrument } }` with blank inputs omitted. Nothing is trimmed or re-cased —
 * a trimmed value is a different instrument, and the backend refuses what it
 * cannot fetch.
 */
export function rateSourcesFromInputs(
  inputs: Record<string, string>,
): { rate_sources: Record<string, string> } {
  const rate_sources: Record<string, string> = {};
  for (const [provider, instrument] of Object.entries(inputs)) {
    if (instrument !== "") rate_sources[provider] = instrument;
  }
  return { rate_sources };
}
