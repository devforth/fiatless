// A halted treasury: the banner, the restore steps and the re-bind door run the same checks.
import { checkCountReason } from "./treasuryCount.js";
import { errorMessageOf, isUuid, type Validation } from "./withdrawalForm.js";

export const REBIND_DOOR = "custom:treasury.rebind";
// The backend's ops.RebindSuffixLength.
export const REBIND_SUFFIX_LENGTH = 6;

export type BindingState = "bound" | "halted" | "restart_pending";
export type LeftBehind = { chain_asset_id: string; amount: string };
export type TreasuryRebind = { at: string; left_behind: LeftBehind[]; previous_address: string | null };
/** Addresses are null for a viewer without the re-bind key. */
export type TreasuryBinding = {
  network_id: string;
  state: BindingState;
  bound_address: string | null;
  derived_address: string | null;
  last_rebind: TreasuryRebind | null;
};

// Each step's words, and the command it runs when it runs one.
export const RESTORE_STEPS = [
  { text: "Put the seed and passphrase that derive the bound treasury back in the api's environment.", command: "" },
  { text: "Recreate the api; the network resumes by itself:", command: "docker compose up -d --force-recreate api" },
] as const;
export const RESTART_STEP = "Restart the api to resume it: docker compose restart api.";

/** The last characters of an address, as the person reads them off the banner. */
export function rebindSuffix(address: string): string {
  return [...address.trim()].slice(-REBIND_SUFFIX_LENGTH).join("");
}

/** What the viewer may read: every state and amount, and the addresses only with the re-bind key. */
export function bindingsForViewer(networks: TreasuryBinding[], mayRebind: boolean): TreasuryBinding[] {
  if (mayRebind) return networks;
  return networks.map((network) => ({
    ...network, bound_address: null, derived_address: null,
    last_rebind: network.last_rebind ? { ...network.last_rebind, previous_address: null } : null,
  }));
}

/** The networks a banner names: halted, or re-bound and waiting for the api's restart. */
export function haltedBindings(networks: TreasuryBinding[]): TreasuryBinding[] {
  return networks.filter((network) => network.state !== "bound");
}

export type RebindSubmission = { network_id: string; typed_suffix: string; reason: string };

// The trust boundary: a network id, six characters typed back and the backend's reason rule.
export function parseRebindSubmission(networkId: unknown, body: unknown): Validation<RebindSubmission> {
  if (!isUuid(networkId)) return { ok: false, error: "A network id is required" };
  const input = (body && typeof body === "object" ? body : {}) as Record<string, unknown>;
  const typed = typeof input.typed_suffix === "string" ? input.typed_suffix.trim() : "";
  if ([...typed].length !== REBIND_SUFFIX_LENGTH) {
    return { ok: false, error: `Type the last ${REBIND_SUFFIX_LENGTH} characters of the new address` };
  }
  const reason = checkCountReason(input.reason);
  if (!reason.ok) return reason;
  return { ok: true, value: { network_id: networkId.toLowerCase(), typed_suffix: typed, reason: reason.value } };
}

/** What the audit row records; the backend reads both back and must find them equal. */
export function rebindDecision(submission: RebindSubmission) {
  return { typed_suffix: submission.typed_suffix, reason: submission.reason };
}

/** Exactly the backend's request: nothing the browser sent rides along. */
export function toRebindRequest(submission: RebindSubmission, consoleAuditEventId: string) {
  return { ...rebindDecision(submission), console_audit_event_id: consoleAuditEventId };
}

const REFUSALS: Record<string, string> = {
  network_not_halted: "Nothing changed: this seed derives the bound treasury. Reload the page.",
  typed_suffix_mismatch: `Nothing changed: type the last ${REBIND_SUFFIX_LENGTH} characters of the new address exactly as shown.`,
  rebind_pending_restart: `Already re-bound. ${RESTART_STEP}`,
  customer_addresses_issued: "Nothing changed: the bound seed issued customer addresses here, and this seed could never sweep them. Restore the right seed.",
  ledger_counts_money: "Nothing changed: the ledger counts money at the bound treasury. Restore the right seed.",
  payout_in_flight: "Nothing changed: a payout here is not finished. Restore the right seed until it is.",
  history_walk_running: "Nothing changed: the bound treasury's history is still being read. Try again in a few minutes.",
};

export function rebindRefusal(status: number, body: unknown): string {
  const error = (body as { error?: unknown } | null)?.error;
  if (status === 409 && error !== null && typeof error === "object") {
    const code = (error as { code?: unknown }).code;
    if (typeof code === "string" && Object.hasOwn(REFUSALS, code)) return REFUSALS[code];
  }
  return errorMessageOf(body, status);
}
