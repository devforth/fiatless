// Chain hues are wayfinding only and never appear without the chain's name, so Tron's red is not an error.

const FAMILIES: Record<string, string> = {
  bitcoin: "bitcoin",
  ethereum: "ethereum",
  solana: "solana",
  tron: "tron",
  xrpl: "xrpl",
  ripple: "xrpl",
  bsc: "bsc",
  binance: "bsc",
  "binance smart chain": "bsc",
  "bnb smart chain": "bsc",
};

/** Tailwind classes, complete literals so Tailwind generates them. */
const HUES: Record<string, string> = {
  bitcoin: "text-chainBitcoin",
  ethereum: "text-chainEthereum",
  solana: "text-chainSolana",
  tron: "text-chainTron",
  xrpl: "text-chainXrpl",
  bsc: "text-chainBsc",
};
const DOTS: Record<string, string> = {
  bitcoin: "bg-chainBitcoin",
  ethereum: "bg-chainEthereum",
  solana: "bg-chainSolana",
  tron: "bg-chainTron",
  xrpl: "bg-chainXrpl",
  bsc: "bg-chainBsc",
};

const familyOf = (name: unknown) => (typeof name === "string" ? FAMILIES[name.trim().toLowerCase()] : undefined);

// Unknown chains get the dim colour, never an invented hue.
export function chainHue(name: unknown): string {
  return HUES[familyOf(name) ?? ""] ?? "text-consoleTextDim";
}

/** The S chain dot's fill: the chain's hue, or the muted grey for a chain without one. */
export function chainDot(name: unknown): string {
  return DOTS[familyOf(name) ?? ""] ?? "bg-consoleTextDim";
}

/** A network as listNetworks names it, the name an operator types back: "Bitcoin Signet", "BNB Smart Chain Testnet". */
export function networkTitle(name: unknown, network: unknown): string {
  const chain = typeof name === "string" ? name.trim() : "";
  const mode = typeof network === "string" ? network.trim() : "";
  // A network an operator added keeps EVM there, and is named by its own name alone, as listNetworks names it.
  if (mode === "" || mode.toUpperCase() === "MAINNET" || mode.toUpperCase() === "EVM") return chain;
  return `${chain} ${mode.charAt(0).toUpperCase()}${mode.slice(1).toLowerCase()}`;
}
