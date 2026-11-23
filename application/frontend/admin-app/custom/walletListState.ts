import { formatConsoleUtc } from "./consoleDate.js";

export type DepositLifecycle = {
  status: string;
  history_sync_status: string | null;
  history_sync_failure_message?: string | null;
  failure_message?: string | null;
};

// As S draws them: a ready address is the usual case, a grey check; only the exceptions take a colour.
export const CUSTOMER_STATUS = {
  ready: { label: "Ready", tone: "ok", icon: "check" },
  syncing: { label: "Syncing", tone: "ok", icon: "clock" },
  not_ready: { label: "Not ready", tone: "warn", icon: "warning" },
  failed: { label: "Failed", tone: "bad", icon: "failed" },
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

// The closed Details on a customer page, in the S order; a failure names itself only when there is one.
export function customerDetails(record: Record<string, unknown>): [string, string][] {
  const type = text(record.actual_address_type);
  const rows: [string, string][] = [
    ["Created", formatConsoleUtc(record.created_at)],
    ["Updated", formatConsoleUtc(record.updated_at)],
    ["Address type", ADDRESS_TYPES[type.toLowerCase()] ?? type],
    ["History sync", word(record.history_sync_status)],
    ["History failure", joined(record.history_sync_failure_code, record.history_sync_failure_message)],
    ["Allocation", word(record.status)],
    ["Attempts", text(record.attempt_count)],
    ["Allocation failure", joined(record.failure_code, record.failure_message)],
    ["Last allocation error", text(record.last_error)],
    ["ID", text(record.id)],
  ];
  return rows.filter(([, value]) => value !== "");
}
