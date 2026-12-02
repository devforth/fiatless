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

// One input per provider, filled from a stored mapping: what the edit form starts from.
export function inputsFromRateSources(value: unknown): Record<string, string> {
  const sources = value !== null && typeof value === "object" && "rate_sources" in value ? value.rate_sources : null;
  const stored = sources !== null && typeof sources === "object" && !Array.isArray(sources) ? sources as Record<string, unknown> : {};
  return Object.fromEntries(RATE_PROVIDERS.map((provider) => {
    const instrument = stored[provider.name];
    return [provider.name, typeof instrument === "string" ? instrument : ""];
  }));
}
