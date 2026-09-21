export type DepositLifecycle = {
  status: string;
  history_sync_status: string | null;
  history_sync_failure_message?: string | null;
  failure_message?: string | null;
};

/** An allocated address is not usable until its history is complete. */
export function depositAcceptance(row: DepositLifecycle) {
  if (row.status === "failed") return { label: "No — allocation failed", tone: "negative", detail: row.failure_message || "Address allocation failed." };
  if (row.history_sync_status === "failed") return { label: "No — history failed", tone: "negative", detail: row.history_sync_failure_message || "History synchronization failed." };
  if (row.status === "active" && row.history_sync_status === "completed") return { label: "Yes", tone: "positive", detail: "" };
  return { label: "Not yet", tone: "warning", detail: row.status === "active" ? (row.history_sync_status === "running" ? "Syncing history" : "Waiting for history") : row.status === "allocating" ? "Allocating address" : "Address queued" };
}

export function walletAddressType(address: string | null, actual: string | null, family: string): string {
  const types: Record<string, string> = { p2pkh: "P2PKH", p2wpkh: "P2WPKH", "p2sh-p2wpkh": "P2SH-P2WPKH", p2tr: "Taproot", eip55: "EIP-55", hex: "EIP-55", base58: "Base58", base58check: "Base58Check", classic: "Classic" };
  if (actual) return types[actual.toLowerCase()] ?? actual;
  if (!address) return "—";
  if (/^(bc1p|tb1p)/i.test(address)) return "Taproot";
  if (/^(bc1q|tb1q)/i.test(address)) return "SegWit";
  if (/^(1|m|n)/.test(address) && /bitcoin/i.test(family)) return "P2PKH";
  if (/^0x[0-9a-f]{40}$/i.test(address)) return "Hex";
  if (/tron/i.test(family)) return "Base58Check";
  if (/solana/i.test(family)) return "Base58";
  if (/xrpl|ripple/i.test(family)) return "Classic";
  return "—";
}
