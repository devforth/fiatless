// Chain hues are wayfinding only and never appear without the chain's mark and name, so Tron's red is not an error.

/** Tailwind text classes, complete literals so Tailwind generates them. */
const HUES: Record<string, string> = {
  bitcoin: "text-chainBitcoin",
  ethereum: "text-chainEthereum",
  solana: "text-chainSolana",
  tron: "text-chainTron",
  xrpl: "text-chainXrpl",
  ripple: "text-chainXrpl",
  bsc: "text-chainBsc",
  binance: "text-chainBsc",
};

// Unknown chains get the dim colour, never an invented hue.
export function chainHue(name: unknown): string {
  if (typeof name !== "string") {
    return "text-consoleTextDim";
  }
  return HUES[name.trim().toLowerCase()] ?? "text-consoleTextDim";
}

export const HUED_CHAINS = Object.keys(HUES);
