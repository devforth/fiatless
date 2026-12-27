import { formatConsoleUtc } from "./consoleDate.js";
import { runbookLink } from "./runbooks.js";

export type DepositLifecycle = {
  history_sync_status: string | null;
  history_sync_failure_code?: string | null;
  history_sync_failure_message?: string | null;
};

const NOT_SWEPT = "Deposits are credited; it is not swept automatically.";

// One plain text per failure code; any other code shows the backend's own message.
export const HISTORY_FAILURE_TEXT: Record<string, string> = {
  history_address_used_before: `Used before Fiatless: this address had activity on the network before Fiatless created it. ${NOT_SWEPT}`,
  history_evm_node_state_nonce_nonzero: `Used before Fiatless: this address has sent transactions, so its history cannot be proven. ${NOT_SWEPT}`,
  history_evm_node_state_code_present: `Used before Fiatless: this address carries contract code, such as a delegation another key set. ${NOT_SWEPT}`,
  history_evm_node_state_balance_mismatch: `The network holds a different balance at this address than Fiatless credited, so coins reached it before Fiatless did. ${NOT_SWEPT}`,
};

const USED_BEFORE = [
  "history_address_used_before",
  "history_evm_node_state_nonce_nonzero",
  "history_evm_node_state_code_present",
];

/** Whether a failed history may be read again: one of an address used before Fiatless never is. */
export const mayRetryHistory = (row: DepositLifecycle) =>
  row.history_sync_status === "failed" && !USED_BEFORE.includes(row.history_sync_failure_code ?? "");

/** The runbook section for a wallet Fiatless will not sweep by itself; none for other failures. */
export function failureLink(row: DepositLifecycle, docs?: string): string {
  return HISTORY_FAILURE_TEXT[row.history_sync_failure_code ?? ""] ? runbookLink("used_before", docs) : "";
}

// As S draws them: a ready address is the usual case, a grey check; only the exceptions take a colour.
export const CUSTOMER_STATUS = {
  ready: { label: "Ready", tone: "ok", icon: "check" },
  syncing: { label: "Syncing", tone: "ok", icon: "clock" },
  failed: { label: "Failed", tone: "bad", icon: "failed" },
} as const;

export type CustomerStatus = keyof typeof CUSTOMER_STATUS;

// Sweeps need completed history, so an address is not ready until then. src/api/wallets.ts STATUS_SQL mirrors this.
export function customerStatus(row: DepositLifecycle): CustomerStatus {
  if (row.history_sync_status === "failed") return "failed";
  return row.history_sync_status === "completed" ? "ready" : "syncing";
}

export function failureReason(row: DepositLifecycle): string {
  return HISTORY_FAILURE_TEXT[row.history_sync_failure_code ?? ""] || row.history_sync_failure_message || "";
}

// Keyed by the AddressType values the API names (fiatless-v1.yaml); walletListState.test.ts holds them to it.
export const ADDRESS_TYPES: Record<string, string> = {
  bech32: "P2WPKH",
  p2tr: "Taproot",
  evm_hex: "EIP-55",
  tron_base58check: "Base58Check",
  solana_base58: "Base58",
  xrpl_classic: "Classic",
};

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
    [
      "History failure",
      HISTORY_FAILURE_TEXT[text(record.history_sync_failure_code)] ??
        joined(record.history_sync_failure_code, record.history_sync_failure_message),
    ],
    ["ID", text(record.id)],
  ];
  return rows.filter(([, value]) => value !== "");
}
