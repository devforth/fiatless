// Every network stores a hash as its own explorers spell it (internal/chainhash), so the stored hash goes in as it is.

const PLACEHOLDER = "{{tx_id}}";
// Hex, 0x-hex and base58 alike: no network spells a hash with anything else.
const HASH = /^[0-9A-Za-z]+$/;

// The template is a database value bound for an href, so it is re-checked here (https, no credentials).
export function explorerTxUrl(template: unknown, txHash: unknown): string | null {
  if (typeof template !== "string" || typeof txHash !== "string" || !HASH.test(txHash)) return null;
  if (!template.includes(PLACEHOLDER)) return null;

  let parsed: URL;
  try {
    parsed = new URL(template.replace(PLACEHOLDER, "x"));
  } catch {
    return null;
  }
  if (parsed.protocol !== "https:") return null;
  if (parsed.username.length > 0 || parsed.password.length > 0) return null;

  return template.replace(PLACEHOLDER, encodeURIComponent(txHash));
}
