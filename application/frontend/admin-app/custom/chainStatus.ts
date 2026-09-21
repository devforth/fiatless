export type ChainRow = Record<string, unknown>;

/** List deep links encode IDs as JSON strings; malformed filters never widen a view. */
export function chainFilterId(value: unknown): string | null | undefined {
  if (value === undefined) return undefined;
  if (typeof value !== "string") return null;
  try {
    const parsed: unknown = JSON.parse(value);
    return typeof parsed === "string" && parsed.trim() !== "" ? parsed : null;
  } catch {
    return null;
  }
}

/** AdminForth expands foreign keys into { pk, label } in list responses. */
export function chainRecordId(value: unknown): string {
  if (typeof value === "string") return value;
  return value && typeof value === "object" && "pk" in value ? String(value.pk ?? "") : "";
}

export function chainTimestamp(value: unknown): number | null {
  if (typeof value !== "string" || !value) return null;
  const at = Date.parse(value);
  return Number.isFinite(at) ? at : null;
}

export function chainAge(value: unknown, now: number): string {
  const at = chainTimestamp(value);
  if (at === null) return "not recorded";
  const seconds = Math.max(0, Math.floor((now - at) / 1000));
  if (seconds < 60) return `${seconds} s ago`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)} min ago`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} h ago`;
  return `${Math.floor(seconds / 86400)} d ago`;
}

/** A cached head stops claiming to describe the node after one minute. */
export function chainHeadFresh(row: ChainRow, now: number): boolean {
  const at = chainTimestamp(row.node_heads_observed_at);
  return at !== null && at <= now + 5_000 && now - at <= 60_000;
}

export function chainScannerState(row: ChainRow, now: number): "Scanning" | "Stalled" | "Halted" | "Waiting" {
  if (row.halted_at) return "Halted";
  const scanned = chainTimestamp(row.last_successful_scan_at);
  if (scanned === null) return "Waiting";
  if (row.scanner_stale !== false || now - scanned >= 300_000) return "Stalled";
  return "Scanning";
}

/** Keep positions exact, including values beyond JavaScript's safe integers. */
export function chainPosition(value: unknown): string {
  if (typeof value === "number" && !Number.isSafeInteger(value)) return "—";
  const raw = String(value ?? "");
  return /^\d+$/.test(raw) ? BigInt(raw).toLocaleString("en-US") : "—";
}

export function previousChainPosition(value: unknown): string {
  const raw = String(value ?? "");
  if (!/^\d+$/.test(raw) || (typeof value === "number" && !Number.isSafeInteger(value))) return "—";
  const position = BigInt(raw);
  return position > 0n ? chainPosition(String(position - 1n)) : "—";
}
