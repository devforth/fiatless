// Explorers want their own hash spelling (0x, bare, UPPER, base58); the stored hash substituted verbatim 404s on most families.

type HashSpelling = "prefixed" | "bare" | "bare_upper" | "base58";

// Unknown families get no link rather than a confidently wrong one.
const SPELLING_BY_CHAIN: Record<string, HashSpelling> = {
  ethereum: "prefixed",
  bsc: "prefixed",
  tron: "bare",
  bitcoin: "bare",
  xrpl: "bare_upper",
  solana: "base58",
};

const PLACEHOLDER = "{{tx_id}}";
const BASE58_ALPHABET = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz";

export function hexToBytes(value: string): Uint8Array | null {
  const hex = value.startsWith("0x") || value.startsWith("0X") ? value.slice(2) : value;
  if (hex.length === 0 || hex.length % 2 !== 0 || !/^[0-9a-fA-F]+$/.test(hex)) return null;
  const bytes = new Uint8Array(hex.length / 2);
  for (let i = 0; i < bytes.length; i++) {
    bytes[i] = Number.parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return bytes;
}

// Leading zero bytes become "1"s: the bignum drops them, which would shorten a Solana signature.
export function bytesToBase58(bytes: Uint8Array): string {
  let leadingZeros = 0;
  while (leadingZeros < bytes.length && bytes[leadingZeros] === 0) leadingZeros++;
  let remaining = 0n;
  for (const byte of bytes) remaining = (remaining << 8n) | BigInt(byte);
  let encoded = "";
  while (remaining > 0n) {
    encoded = BASE58_ALPHABET[Number(remaining % 58n)] + encoded;
    remaining /= 58n;
  }
  return "1".repeat(leadingZeros) + encoded;
}

function spellHash(hash: string, spelling: HashSpelling): string | null {
  const bare = hash.startsWith("0x") || hash.startsWith("0X") ? hash.slice(2) : hash;
  if (bare.length === 0) return null;
  switch (spelling) {
    case "prefixed":
      return `0x${bare}`;
    case "bare":
      return bare;
    case "bare_upper":
      return bare.toUpperCase();
    case "base58": {
      const bytes = hexToBytes(bare);
      return bytes ? bytesToBase58(bytes) : null;
    }
  }
}

// The template is a database value bound for an href, so it is re-checked here (https, no credentials).
export function explorerTxUrl(template: unknown, txHash: unknown, chainCode: unknown): string | null {
  if (typeof template !== "string" || typeof txHash !== "string" || typeof chainCode !== "string") {
    return null;
  }
  const spelling = SPELLING_BY_CHAIN[chainCode];
  if (!spelling) return null;
  if (!template.includes(PLACEHOLDER)) return null;

  let parsed: URL;
  try {
    parsed = new URL(template.replace(PLACEHOLDER, "x"));
  } catch {
    return null;
  }
  if (parsed.protocol !== "https:") return null;
  if (parsed.username.length > 0 || parsed.password.length > 0) return null;

  const spelled = spellHash(txHash, spelling);
  if (!spelled) return null;
  return template.replace(PLACEHOLDER, encodeURIComponent(spelled));
}


// The spelling the row's explorer link used, recovered from the URL since the row has no chain code.
// "prefixed" goes before "bare", which is a substring of it.
export function displayedHash(storedHash: unknown, explorerUrl: unknown): string {
  const stored = typeof storedHash === "string" ? storedHash : "";
  const url = typeof explorerUrl === "string" ? explorerUrl : "";
  if (stored.length === 0 || url.length === 0) return stored;
  const spellings: HashSpelling[] = ["prefixed", "bare_upper", "base58", "bare"];
  for (const spelling of spellings) {
    const spelled = spellHash(stored, spelling);
    if (spelled && url.includes(encodeURIComponent(spelled))) return spelled;
  }
  return stored;
}
