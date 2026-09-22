/**
 * The console's view of the sweep control plane, straight from the backend's
 * /api/v1/sweeps routes through the console proxy. Nothing here decides
 * anything: a session is the lane's row, a policy is the database's row, and
 * a refusal is shown with the backend's own reason code.
 *
 * Every fetch below spells its absolute path out, so consoleRoutes.test.ts can
 * see that each one sits under the auth cookie's /admin path.
 */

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
  updated_at: string;
};

export type SweepPolicyAnswer = {
  chain_asset_id: string;
  sweep_enabled: boolean;
  minimum_sweep_amount: string | null;
  retain_amount: string | null;
  audit_event_id: string;
};

/**
 * A 409 from the backend: the reason code the operator can act on, verbatim,
 * and the sentence that says how.
 */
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

/** Decodes the backend's answer; a 409 becomes a SweepRefusedError, anything else not ok an Error. */
export async function answerOf<T>(response: Response): Promise<T> {
  const body: unknown = await response.json().catch(() => null);
  if (response.status === 409) {
    const refusal = (body ?? {}) as { reason?: unknown; message?: unknown };
    throw new SweepRefusedError(
      typeof refusal.reason === "string" ? refusal.reason : "refused",
      typeof refusal.message === "string" ? refusal.message : "The backend refused the request.",
    );
  }
  if (!response.ok) {
    const stated = (body as { error?: unknown } | null)?.error;
    throw new Error(
      typeof stated === "string" && stated !== "" ? stated : `The request failed (${response.status}).`,
    );
  }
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

export async function loadSweepAssets(
  networkId: string,
): Promise<{ network_id: string; lane_enabled: boolean; assets: SweepAsset[] }> {
  return answerOf(
    await fetch(`/admin/api/sweeps/assets?network_id=${encodeURIComponent(networkId)}`, getJSON()),
  );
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

/** The first eight characters: enough to tell sessions apart on a page. */
export function shortId(id: string): string {
  return id.slice(0, 8);
}
