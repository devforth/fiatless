// A halted treasury: the banner, the restore steps and the start-over door run the same checks.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const REBIND_DOOR = "custom:treasury.rebind";

export type BindingState = "bound" | "halted" | "restart_pending";
export type LeftBehind = { chain_asset_id: string; amount: string };
export type TreasuryRebind = { at: string; left_behind: LeftBehind[]; previous_address: string | null };
/** What starting a halted network over removes; the amounts are the last ones known. */
export type StartOverAsset = {
  chain_asset_id: string;
  symbol: string;
  ledger: string;
  at_treasury: string;
  at_customer_addresses: string;
};
export type StartOverPreview = {
  // seed_changed: this seed derives another treasury; chain_reset: the node lost the chain it was read on.
  reason: "seed_changed" | "chain_reset";
  network_name: string;
  customer_addresses: number;
  payments: number;
  payouts: number;
  sweeps: number;
  in_flight: number;
  assets: StartOverAsset[];
};
/** Addresses are null for a viewer without the start-over key. */
export type TreasuryBinding = {
  network_id: string;
  state: BindingState;
  bound_address: string | null;
  derived_address: string | null;
  last_rebind: TreasuryRebind | null;
  start_over: StartOverPreview | null;
  // The bound treasury had activity on chain before Fiatless bound it: a warning, never a halt.
  treasury_used_before: boolean;
};

export const TREASURY_USED_BEFORE =
  "This treasury had activity on chain before Fiatless bound it. If anyone else " +
  "ever held its seed, a permit or permission they signed can still move its money: move it to a treasury nobody " +
  "else has held.";

// Each step's words, and the command it runs when it runs one.
export const RESTORE_STEPS = [
  { text: "Put the seed and passphrase that derive the bound treasury back in the api's environment.", command: "" },
  { text: "Recreate the api; the network resumes by itself:", command: "docker compose up -d --force-recreate api" },
] as const;
export const RESTART_STEP = "Restart the api to resume it: docker compose restart api.";

/** What the viewer may read: every state and amount, and the addresses only with the start-over key. */
export function bindingsForViewer(networks: TreasuryBinding[], mayRebind: boolean): TreasuryBinding[] {
  if (mayRebind) return networks;
  return networks.map((network) => ({
    ...network,
    bound_address: null,
    derived_address: null,
    last_rebind: network.last_rebind ? { ...network.last_rebind, previous_address: null } : null,
  }));
}

/** The networks a banner names: halted, reset under it, or started over and waiting for the api's restart. */
export function haltedBindings(networks: TreasuryBinding[]): TreasuryBinding[] {
  return networks.filter((network) => network.state !== "bound" || network.start_over !== null);
}

export type StartOverSubmission = { network_id: string; typed_name: string; reason: string };

// The trust boundary: a network id, its name typed back and the backend's reason rule.
export function parseStartOverSubmission(networkId: unknown, body: unknown): Validation<StartOverSubmission> {
  if (!isUuid(networkId)) return { ok: false, error: "A network id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const typed = typeof input.typed_name === "string" ? input.typed_name.trim() : "";
  if (typed === "" || typed.length > 255) return { ok: false, error: "Type the network's name" };
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return { ok: true, value: { network_id: networkId.toLowerCase(), typed_name: typed, reason: reason.value } };
}

/** What the audit row records; the backend reads both back and must find them equal. */
export function startOverDecision(submission: StartOverSubmission) {
  return { typed_name: submission.typed_name, reason: submission.reason };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toStartOverRequest(submission: StartOverSubmission, consoleAuditEventId: string) {
  return { ...startOverDecision(submission), console_audit_event_id: consoleAuditEventId };
}

const REFUSALS: Record<string, string> = {
  network_not_halted: "Nothing changed: this seed derives the bound treasury. Reload the page.",
  typed_name_mismatch: "Nothing changed: type the network's name exactly as shown.",
  rebind_pending_restart: `Already started over. ${RESTART_STEP}`,
  payout_in_flight:
    "Nothing changed: a payout or sweep here is not finished. Let it finish under the seed that signed it, or fail it, first.",
  network_busy: "Nothing changed: another write held this network's rows. Try again.",
  rows_still_referenced:
    "Nothing changed: another table still points at this network's rows. Remove what points at them, then try again.",
};

export function startOverRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
