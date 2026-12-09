/** Link to a network's explorer home, preserving Signet paths and Solana's cluster query. */
export function blockchainExplorer(value: unknown): URL | null {
  if (typeof value !== "string") return null;
  const home = value.replace(/(?:tx|transaction|transactions)\/\{\{tx_id\}\}/, "");
  if (home.includes("{{")) return null;
  try {
    const url = new URL(home);
    return url.protocol === "https:" && !url.username && !url.password ? url : null;
  } catch {
    return null;
  }
}
