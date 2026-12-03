// Every fetch spells its absolute path so consoleRoutes.test.ts can check it sits under the cookie's /admin path.
import { errorMessageOf } from "./withdrawalForm.js";

/**
 * A row of GET /admin/api/sweeps: a sweep, a gas top-up or a Bitcoin consolidation run, newest first. No address or
 * hash leaves the console (api/sweeps.ts SWEEP_FIELDS): sent says whether its transaction exists.
 */
export type SweepRow = {
  id: string;
  network_id: string;
  kind: "sweep" | "gas_top_up" | "consolidation";
  asset_id: string;
  asset_key: string;
  symbol: string;
  amount: string | null;
  fee: string | null;
  status: string;
  sent: boolean;
  failure_code: string | null;
  // What a queued one waits on: gas_top_up, or the last wait its lane recorded.
  waiting_code: string | null;
  // The gas top-up a token sweep waits on.
  after_withdrawal_id: string | null;
  created_at: string;
  completed_at: string | null;
};

/** POST /admin/api/sweeps/sessions: what Sweep now queued, and why the rest queued nothing, most first. */
export type SweepNowAnswer = { network_id: string; queued: string[]; reasons: { reason: string; count: number }[] };

export type SweepAsset = {
  id: string;
  asset_key: string;
  standard: string;
  symbol: string;
  name: string;
  state: string;
  sweep_enabled: boolean;
  minimum_sweep_amount: string | null;
  retain_amount: string | null;
  // "set" by a person, "default" by the network.
  source: "set" | "default" | null;
  // A person stopped its sweeping: the network's default leaves it alone.
  declined: boolean;
  updated_at: string;
};

/** GET /admin/api/sweeps/assets: the network's sweeping, as its page shows it. */
export type SweepState = {
  network_id: string;
  lane_enabled: boolean;
  // Why this deployment left the network's lane out, when it did for a reason (no history lane).
  lane_reason: string | null;
  auto_sweep: boolean;
  // Auto sweep's pace in minutes; null opens a pass on every tick.
  interval_minutes: number | null;
  opens_now: boolean;
  last_sweep_at: string | null;
  assets: SweepAsset[];
};

export type SweepSwitchAnswer = {
  network_id: string;
  auto_sweep: boolean;
  interval_minutes: number | null;
  needs_minimum: string[];
  audit_event_id: string;
};

export type SweepPolicyAnswer = {
  asset_id: string;
  sweep_enabled: boolean;
  minimum_sweep_amount: string | null;
  retain_amount: string | null;
  audit_event_id: string;
};

export class SweepRefusedError extends Error {
  constructor(
    public readonly reason: string,
    message: string,
  ) {
    super(message);
    this.name = "SweepRefusedError";
  }
}

const REQUEST_TIMEOUT_MS = 30000;

function postJSON(payload: unknown): RequestInit {
  return {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
    cache: "no-store",
    signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
  };
}

function getJSON(): RequestInit {
  return { cache: "no-store", signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS) };
}

export async function answerOf<T>(response: Response): Promise<T> {
  const body: unknown = await response.json().catch(() => null);
  if (response.status === 409) {
    const refusal = (body as { error?: { code?: unknown; message?: unknown } } | null)?.error;
    throw new SweepRefusedError(
      typeof refusal?.code === "string" ? refusal.code : "refused",
      typeof refusal?.message === "string" ? refusal.message : "The backend refused the request.",
    );
  }
  if (!response.ok) throw new Error(errorMessageOf(body, response.status));
  return body as T;
}

/** Plans the network's sweeps now, past Auto sweep's switch and interval. */
export async function sweepNow(networkId: string): Promise<SweepNowAnswer> {
  return answerOf(await fetch(`/admin/api/sweeps/sessions`, postJSON({ network_id: networkId })));
}

export async function loadSweeps(networkId: string): Promise<{ network_id: string; sweeps: SweepRow[] }> {
  return answerOf(await fetch(`/admin/api/sweeps?network_id=${encodeURIComponent(networkId)}`, getJSON()));
}

export async function loadSweepAssets(networkId: string): Promise<SweepState> {
  return answerOf(
    await fetch(`/admin/api/sweeps/assets?network_id=${encodeURIComponent(networkId)}`, getJSON()),
  );
}

/** Turns a network's auto sweep off (every policy kept) or on (its defaults written); applies at the next tick. */
export async function setSweepSwitch(networkId: string, enabled: boolean, reason: string): Promise<SweepSwitchAnswer> {
  return answerOf(
    await fetch(`/admin/api/sweeps/networks/${encodeURIComponent(networkId)}`, postJSON({ enabled, reason })),
  );
}

/** 0 clears it: Auto sweep opens a pass on every tick of the lane again. */
export async function setSweepInterval(networkId: string, minutes: number, reason: string): Promise<SweepSwitchAnswer> {
  return answerOf(await fetch(`/admin/api/sweeps/networks/${encodeURIComponent(networkId)}/interval`,
    postJSON({ interval_minutes: minutes, reason })));
}

/** Why Auto sweep cannot run here, in a few words: the backend's reason up to its first colon, or the deployment. */
export function notRunningText(reason: string | null | undefined): string {
  const lead = reason?.split(":")[0]?.trim();
  return lead ? `Not running: ${lead}` : "Not running in this deployment";
}

/** Auto sweep's pace in words: "No interval" when none is set. */
export function intervalText(minutes: number | null | undefined): string {
  if (!minutes) return "No interval";
  if (minutes % 1440 === 0) return minutes === 1440 ? "Every day" : `Every ${minutes / 1440} days`;
  if (minutes % 60 === 0) return minutes === 60 ? "Every hour" : `Every ${minutes / 60} hours`;
  return minutes === 1 ? "Every minute" : `Every ${minutes} minutes`;
}

// A code nobody has worded yet reads as words, never dropped.
const words = (code: string) => {
  const spaced = code.replaceAll("_", " ");
  return spaced.charAt(0).toUpperCase() + spaced.slice(1);
};
const worded = (table: Record<string, string>, code: string | null | undefined) =>
  !code ? "" : Object.hasOwn(table, code) ? table[code] : words(code);

// Why a sweep ended or waits, as its lane wrote it (the family lanes' codes).
const SWEEP_CODES: Record<string, string> = {
  sweep_stale: "Its balance or fee moved; it is planned again",
  sweep_not_admitted: "Its policy, its asset or the treasury changed; it is planned again",
  deposit_account_not_found: "The address's account is not on the network",
  gas_top_up_failed: "Its gas top-up failed",
  gas_already_there: "Gas was already there",
  deposit_key_mismatch: "Its key derives another address",
  insufficient_balance: "Not enough at the address",
  source_refuses_the_sweep: "The address cannot send it",
  token_refused: "The token refuses the transfer",
  attempts_exhausted: "Gave up after all retries",
  deposit_nonce_unproven: "Waiting for the address's nonce",
  node_not_ready: "Waiting for the node",
  node_rejected: "The node refused its send",
  send_outcome_unknown: "Waiting for the node to say whether it went out",
  treasury_funds_insufficient: "The treasury cannot pay the fee",
  treasury_rent_exempt_minimum_insufficient: "The treasury's SOL is below its rent floor",
  treasury_token_account_unusable: "The treasury's token account is unusable",
  treasury_requires_destination_tag: "The treasury requires a destination tag",
  treasury_requires_deposit_authorization: "The treasury requires deposit authorization",
  treasury_account_unfunded: "The treasury account is not funded",
  fee_below_node_floor: "The fee is below the node's floor",
  xrpl_sequence_used_unseen: "An unseen send used its sequence",
  blockhash_expired_without_inclusion: "Expired before a block took it",
  network_fee_above_limit: "The network fee is above its limit",
  below_sweep_minimum: "Below the minimum",
};

export type SweepMark = {
  word: string;
  tone: "good" | "warn" | "bad" | "ok";
  icon: "check" | "clock" | "warning" | "cross" | "failed";
  reason: string;
};

/** A sweep's status in words, as a payout's reads: a sweep that ended before sending anything is Cancelled. */
export function sweepMark(row: Pick<SweepRow, "status" | "sent" | "failure_code" | "waiting_code">): SweepMark {
  if (row.status === "confirmed") return { word: "Done", tone: "good", icon: "check", reason: "" };
  if (row.status === "failed") {
    const reason = worded(SWEEP_CODES, row.failure_code);
    return row.sent ? { word: "Failed", tone: "bad", icon: "cross", reason } : { word: "Cancelled", tone: "ok", icon: "failed", reason };
  }
  if (row.status === "queued" && row.waiting_code === "gas_top_up") return { word: "Waiting for gas", tone: "ok", icon: "clock", reason: "" };
  if (row.status === "queued" && row.waiting_code) {
    return { word: "Waiting", tone: "warn", icon: "warning", reason: worded(SWEEP_CODES, row.waiting_code) };
  }
  return { word: "Sweeping", tone: "ok", icon: "clock", reason: "" };
}

/** What a row moves: its coin, or, for a gas top-up, the coin of the sweep that waits on it when the page holds it. */
export function sweepWhat(row: SweepRow, rows: readonly SweepRow[]): string {
  if (row.kind !== "gas_top_up") return row.symbol || row.asset_key;
  const sweep = rows.find((other) => other.after_withdrawal_id === row.id);
  return sweep ? `Gas for ${sweep.symbol || sweep.asset_key} sweep` : "Gas top-up";
}

// Why Sweep now queued nothing for an address's asset (sweeps.Reason*).
const NOW_REASONS: Record<string, string> = {
  below_minimum: "below the minimum",
  used_before_fiatless: "used before Fiatless",
  not_checked_yet: "not checked yet",
  in_flight: "already sweeping",
  set_aside: "set aside",
  token_refused: "token refuses",
  treasury_refuses: "token refuses the treasury",
  fee_above_cap: "fee above the cap",
  // Solana's planner alone: the treasury pays every sweep's fee.
  fee_payer_short: "waiting for the treasury's SOL",
  waiting: "waiting",
};

/** Sweep now's answer: what it started, and why the rest waits, each with how many addresses it names. */
export function sweepNowText(answer: SweepNowAnswer): { started: string; reasons: string } {
  const count = answer.queued.length;
  const started = count === 0 ? "Nothing to sweep now." : `Queued ${count} ${count === 1 ? "transfer" : "transfers"}.`;
  const reasons = answer.reasons
    .map((entry) => `${entry.count} ${Object.hasOwn(NOW_REASONS, entry.reason) ? NOW_REASONS[entry.reason] : words(entry.reason).toLowerCase()}`)
    .join(" · ");
  return { started, reasons: reasons ? `Not swept: ${reasons}` : "" };
}

export async function setSweepPolicy(
  chainAssetId: string,
  minimum: string,
  retain: string,
  reason: string,
): Promise<SweepPolicyAnswer> {
  return answerOf(
    await fetch(
      `/admin/api/sweeps/assets/${encodeURIComponent(chainAssetId)}`,
      postJSON({ sweep_enabled: true, minimum_sweep_amount: minimum, retain_amount: retain, reason }),
    ),
  );
}

export async function removeSweepPolicy(chainAssetId: string, reason: string): Promise<SweepPolicyAnswer> {
  return answerOf(
    await fetch(
      `/admin/api/sweeps/assets/${encodeURIComponent(chainAssetId)}`,
      postJSON({ sweep_enabled: false, reason }),
    ),
  );
}
