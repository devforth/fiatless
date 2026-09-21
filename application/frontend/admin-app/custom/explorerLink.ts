// A transaction's page on its chain's block explorer.
//
// `blockchains.explorer_url` is a template with one placeholder --
// "https://nile.tronscan.org/#/transaction/{{tx_id}}" -- and the substitution
// is not a string replace, because the hash this console stores is not the
// spelling any of these explorers want.
//
// Every chain canonicalises its transaction hash to "0x" + lowercase hex
// (internal/chainsync/*/decoder.go, and the CHECK that keeps a second spelling
// out of the column). Etherscan is the only family that wants it back that
// way. Tronscan and mempool.space want bare hex, the XRPL explorers want bare
// uppercase, and Solscan wants the base58 signature -- the 64 bytes the hex
// encodes, in a different alphabet entirely. Substituting the stored value
// verbatim produces a URL that 404s on four families out of six while looking
// perfectly well-formed.

/** How a family spells the hash the database stores as "0x"+hex. */
type HashSpelling = "prefixed" | "bare" | "bare_upper" | "base58";

/**
 * Keyed by `chains.code`, the family catalog db_init.go seeds.
 *
 * A code that is not here gets no link at all. That is deliberate: a chain
 * added later whose explorer wants some seventh spelling would otherwise get a
 * confidently wrong URL, and an operator who follows a wrong explorer link is
 * looking at another transaction, or at nothing, while believing otherwise.
 */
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

/** The bytes a "0x"-prefixed lowercase hex string encodes, or null if it is not one. */
export function hexToBytes(value: string): Uint8Array | null {
  const hex = value.startsWith("0x") || value.startsWith("0X") ? value.slice(2) : value;
  if (hex.length === 0 || hex.length % 2 !== 0 || !/^[0-9a-fA-F]+$/.test(hex)) return null;
  const bytes = new Uint8Array(hex.length / 2);
  for (let i = 0; i < bytes.length; i++) {
    bytes[i] = Number.parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return bytes;
}

/**
 * Base58 of a byte string, Bitcoin alphabet, no checksum.
 *
 * Each leading zero byte becomes one "1" -- they carry no magnitude, so the
 * bignum below drops them, and a Solana signature that begins with a zero byte
 * would otherwise be one character short and address a different transaction.
 */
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

/** The stored hash, written the way this family's explorer expects it. */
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

/**
 * The explorer URL for one transaction, or null when there is nothing safe to
 * build.
 *
 * Null on: a family with no known spelling, a template that is not absolute
 * HTTPS, a template missing the placeholder, a template carrying credentials,
 * or a hash that is not hex. The caller renders plain text in that case -- a
 * transaction hash is worth reading even when it is not worth clicking.
 *
 * The template is a database value and ends up in an href, so it is checked
 * rather than trusted: the Add EVM Chain door validates it on the way in
 * (internal/routes/blockchains/routes.go), and this checks it again on the way
 * out, because the two ends are years apart and only one of them is in front
 * of the operator.
 */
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


/**
 * The hash written the way the row's own explorer link writes it.
 *
 * The list cell used to print the stored value, which is the right spelling on
 * exactly one family: an XRPL row showed "0x627e..." beside a link to
 * "627E75A0...", and a Bitcoin row showed a "0x" its explorer has never heard
 * of. What an operator copies out of this console has to be the string that
 * finds the transaction again.
 *
 * The chain code is not on the row -- only the finished URL is -- so the
 * spelling is recovered by asking which of the four the URL was built with,
 * rather than by parsing the template, whose placeholder position is a
 * database value. "prefixed" is tried first because every other spelling is a
 * substring of it. Falls back to the stored value: an unrecognised URL means
 * only that this function is behind the link builder, and the stored hash is
 * still worth reading.
 */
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
