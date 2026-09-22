import { formatConsoleDateTime } from "./consoleDate.js";

export type DepositLifecycle = {
  status: string;
  history_sync_status: string | null;
  history_sync_failure_message?: string | null;
  failure_message?: string | null;
};

export const CUSTOMER_STATUS = {
  ready: { label: "Ready", tone: "positive" },
  syncing: { label: "Syncing history", tone: "warning" },
  not_ready: { label: "Not ready", tone: "warning" },
  failed: { label: "Failed", tone: "negative" },
} as const;

export type CustomerStatus = keyof typeof CUSTOMER_STATUS;

// Sweeps need completed history, so an allocated address is not ready until then. api/wallets.ts STATUS_SQL mirrors this.
export function customerStatus(row: DepositLifecycle): CustomerStatus {
  if (row.status === "failed" || row.history_sync_status === "failed") return "failed";
  if (row.status !== "active") return "not_ready";
  return row.history_sync_status === "completed" ? "ready" : "syncing";
}

export function failureReason(row: DepositLifecycle): string {
  return (row.status === "failed" ? row.failure_message : row.history_sync_failure_message) || "";
}

const ADDRESS_TYPES: Record<string, string> = { p2pkh: "P2PKH", p2wpkh: "P2WPKH", "p2sh-p2wpkh": "P2SH-P2WPKH", p2tr: "Taproot", eip55: "EIP-55", hex: "EIP-55", base58: "Base58", base58check: "Base58Check", classic: "Classic" };

const text = (value: unknown) => (value === null || value === undefined ? "" : String(value));
const word = (value: unknown) => text(value).charAt(0).toUpperCase() + text(value).slice(1);
const joined = (code: unknown, message: unknown) => [text(code), text(message)].filter(Boolean).join(": ");

// The collapsed Details block on a customer page; empty facts are left out.
export function customerDetails(record: Record<string, unknown>): [string, string][] {
  const type = text(record.actual_address_type);
  const rows: [string, string][] = [
    ["Address type", ADDRESS_TYPES[type.toLowerCase()] ?? type],
    ["History sync", [word(record.history_sync_status), formatConsoleDateTime(record.history_sync_completed_at)].filter(Boolean).join(" · ")],
    ["History failure", joined(record.history_sync_failure_code, record.history_sync_failure_message)],
    ["Allocation", word(record.status)],
    ["Allocation attempts", text(record.attempt_count)],
    ["Allocation failure", joined(record.failure_code, record.failure_message)],
    ["Last allocation error", text(record.last_error)],
    ["ID", text(record.id)],
    ["Updated", formatConsoleDateTime(record.updated_at)],
  ];
  return rows.filter(([, value]) => value !== "");
}
