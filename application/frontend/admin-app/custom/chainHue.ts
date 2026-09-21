// Role 4: chain identity.
//
// A chain's hue is wayfinding — it tells you which ledger you are looking at,
// and nothing else. It is never a status, and it never appears without the
// chain's mark AND its name, which is what stops Tron's red reading as an
// error and Solana's green reading as settled. Those two collisions are real:
// #FF5C5C sits a step from the console's failure colour and #19E3A0 a step
// from its settled colour, and the canvas allows it precisely because the hue
// carries nothing on its own.
//
// Because of that rule this file exports a LOOKUP, not a component: the caller
// supplies the mark and the word. `chainLogo.ts` already owns the mark.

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

/**
 * The hue class for a chain, by protocol or family name.
 *
 * An unknown chain gets the dim text colour rather than a colour picked by
 * hashing its name: a hue invented for a chain nobody has reviewed would be
 * the one thing on the page claiming an identity the console does not have.
 */
export function chainHue(name: unknown): string {
  if (typeof name !== "string") {
    return "text-consoleTextDim";
  }
  return HUES[name.trim().toLowerCase()] ?? "text-consoleTextDim";
}

/** The names this console has a reviewed hue for. */
export const HUED_CHAINS = Object.keys(HUES);
