// Every fetch spells its absolute path so consoleRoutes.test.ts can check it sits under the cookie's /admin path.
import { minutesText } from "./homeBalances.js";
import { errorMessageOf } from "./withdrawalForm.js";

export type SweepSession = {
  id: string;
  network_id: string;
  chain_asset_id: string;
  asset_key: string;
  standard: string;
  state: string;
  failure_code: string | null;
  created_by: string;
  opened_at: string;
  completed_at: string | null;
  items_total: number;
  items_queued: number;
  items_reserved: number;
  items_settled: number;
  items_skipped: number;
};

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
  chain_asset_id: string;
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

/** Runs the network's lane tick now; answers every session open afterwards. */
export async function openSweepSession(
  networkId: string,
): Promise<{ network_id: string; sessions: SweepSession[] }> {
  return answerOf(await fetch(`/admin/api/sweeps/sessions`, postJSON({ network_id: networkId })));
}

export async function loadSweepSessions(
  networkId: string,
): Promise<{ network_id: string; sessions: SweepSession[] }> {
  return answerOf(
    await fetch(`/admin/api/sweeps/sessions?network_id=${encodeURIComponent(networkId)}`, getJSON()),
  );
}

export async function loadSweepAssets(networkId: string): Promise<SweepState> {
  return answerOf(
    await fetch(`/admin/api/sweeps/assets?network_id=${encodeURIComponent(networkId)}`, getJSON()),
  );
}

/** An EVM sweep case waiting for a person (GET /admin/api/sweeps/cases). */
export type SweepCase = {
  id: string;
  network_id: string;
  chain_name: string;
  network: string | null;
  leg_id: string;
  leg_kind: string;
  symbol: string;
  reason: string;
  last_code: string | null;
  attention_requested_at: string;
  age_seconds: number;
};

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

/** Auto sweep's pace in words: "No interval" when none is set. */
export function intervalText(minutes: number | null | undefined): string {
  if (!minutes) return "No interval";
  if (minutes % 1440 === 0) return minutes === 1440 ? "Every day" : `Every ${minutes / 1440} days`;
  if (minutes % 60 === 0) return minutes === 60 ? "Every hour" : `Every ${minutes / 60} hours`;
  return minutes === 1 ? "Every minute" : `Every ${minutes} minutes`;
}

const LEG_KINDS: Record<string, string> = { native_transfer: "Transfer", token_transfer: "Token transfer", gas_top_up: "Gas top-up" };
const SWEEP_REASONS: Record<string, string> = {
  max_fee_below_base_fee: "No block takes it at its signed fee",
  nonce_consumed_elsewhere: "Another transaction took its nonce",
  reconciliation_attempts_exhausted: "Reconciliation ran out of attempts",
};
const words = (code: unknown) => typeof code === "string" && code !== "" ? code.replaceAll("_", " ") : "not recorded";
const worded = (table: Record<string, string>, code: string) => Object.hasOwn(table, code) ? table[code] : words(code);

/** One row of the page: a code nobody has worded yet shows as words, never dropped. */
export function sweepCaseLine(item: SweepCase) {
  return {
    leg: `${worded(LEG_KINDS, item.leg_kind)} · ${item.symbol}`,
    reason: worded(SWEEP_REASONS, item.reason),
    lastCode: item.last_code && item.last_code !== item.reason ? `Last: ${words(item.last_code)}` : "",
    waited: minutesText(Math.floor(item.age_seconds / 60)),
  };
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
