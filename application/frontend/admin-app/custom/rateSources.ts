// Mirrors internal/rates/providers.go; the labels are guidance only, the backend validates.
export const RATE_PROVIDERS = [
  { name: "kraken", label: "Kraken — uppercase pair ending in USD", example: "XXBTZUSD" },
  { name: "bitfinex", label: "Bitfinex — t + symbol + USD", example: "tBTCUSD" },
  { name: "bitstamp", label: "Bitstamp — lowercase pair ending in usd", example: "btcusd" },
  { name: "gemini", label: "Gemini — lowercase pair ending in usd", example: "btcusd" },
  { name: "btse", label: "BTSE — uppercase pair ending in -USD", example: "BTC-USD" },
] as const;

// Not trimmed or re-cased: that would be a different instrument.
export function rateSourcesFromInputs(
  inputs: Record<string, string>,
): { rate_sources: Record<string, string> } {
  const rate_sources: Record<string, string> = {};
  for (const [provider, instrument] of Object.entries(inputs)) {
    if (instrument !== "") rate_sources[provider] = instrument;
  }
  return { rate_sources };
}
