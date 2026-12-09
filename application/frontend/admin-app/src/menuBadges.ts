// The sidebar's counts. AdminForth computes badges for entries the viewer cannot see, so each checks the key first.
// Every badge runs on each page load: one count per part, and a failed part is logged and counts nothing.
import { readShortfalls } from "./api/overview.js";
import { actionableKinds, type CaseKind } from "../custom/shared/caseKinds.js";
import type { DeploymentMode } from "../custom/shared/deploymentMode.js";
import { sessionCan } from "./permissions.js";

type Client = { query(sql: string, params?: unknown[]): Promise<{ rows: Record<string, unknown>[] }> };
type Badged = { resource(id: string): { dataConnector: { client: Client } } };

// One count per kind, so a kind whose read fails drops out alone.
export const NONCE_CASES_SQL = `
  SELECT count(*)::int AS n FROM public.outbound_reconciliation_cases
   WHERE status IN ('operator_attention')
     AND (reason_code = 'nonce_consumed_elsewhere' OR attention_reason_code = 'nonce_consumed_elsewhere'
          OR last_safe_error_code = 'reconciliation_nonce_advanced')
`;

export const OPEN_INCIDENTS_COUNT_SQL = `
  SELECT count(*)::int AS n FROM public.treasury_incidents WHERE acknowledged_at IS NULL
`;

export const OPEN_DEPOSIT_GAPS_SQL = `
  SELECT count(*)::int AS n FROM public.deposit_gaps WHERE kind = 'deposit_gap' AND status IN ('open')
`;

// The Arrivals tab's undecided rows: one per payment and asset, as each is decided (api/paymentArrivals.ts ARRIVALS_SQL).
// The open incidents (uq_unrequested_arrival_incidents_open), then each one's shares by the payments' primary key: a
// lateral, so the walk never starts from every payment ever shared.
export const OPEN_ARRIVALS_SQL = `
  SELECT count(DISTINCT (share.chain_transaction_id, incident.chain_asset_id))::int AS n
    FROM public.unrequested_arrival_incidents AS incident
   CROSS JOIN LATERAL (SELECT payment.chain_transaction_id FROM public.unrequested_arrival_payments AS payment
                        WHERE payment.incident_id = incident.id OFFSET 0) AS share
   WHERE incident.status IN ('open')
`;

export const CASE_BADGE_SQL: Readonly<Partial<Record<CaseKind["id"], string>>> = {
  payout_nonce: NONCE_CASES_SQL,
  treasury_incident: OPEN_INCIDENTS_COUNT_SQL,
  deposit_gap: OPEN_DEPOSIT_GAPS_SQL,
  arrival: OPEN_ARRIVALS_SQL,
};

// When it failed is its completed_at (ck_withdrawals_terminal); updated_at moves on later writes. A payout waiting for
// approval waits for a person, whoever may approve it.
export const FAILED_PAYOUTS_SQL = `
  SELECT count(*)::int AS n FROM public.withdrawals
   WHERE kind = 'payout'
     AND (status = 'needs_approval' OR (status = 'failed' AND completed_at > now() - interval '24 hours'))
`;

// This mode's live scanners that are halted, failing or stale (an unknown staleness counts). A console-added EVM
// network ('EVM') is always this mode's.
export const NETWORKS_BEHIND_SQL = `
  SELECT count(*)::int AS n
    FROM public.chain_sync_checkpoints AS point
    JOIN public.blockchains AS chain ON chain.id = point.blockchain_id
   WHERE point.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
     AND (chain.network = 'EVM' OR (chain.network = 'MAINNET') = $1::boolean)
     AND (point.halted_at IS NOT NULL OR point.scanner_stale IS NOT FALSE OR point.last_error IS NOT NULL)
`;

export const BADGE_TOOLTIPS = {
  cases: "Cases you can act on",
  payouts: "Waiting for approval or funds, or failed in 24 h",
  networks: "Not up to date",
} as const;

const clientOf = (adminforth: unknown) => (adminforth as Badged).resource("wallets").dataConnector.client;
const shown = (total: number) => (total > 0 ? String(total) : "");

async function counted(what: string, read: () => Promise<number>): Promise<number> {
  try {
    return await read();
  } catch (error: unknown) {
    console.error(`${what} badge failed: ${error instanceof Error ? error.message : String(error)}`);
    return 0;
  }
}

const countOf =
  (client: Client, sql: string, params: unknown[] = []) =>
  async () =>
    Number((await client.query(sql, params)).rows[0]?.n ?? 0);

export function casesBadge() {
  return async (adminUser: unknown, adminforth: unknown): Promise<string> => {
    const kinds = actionableKinds(adminUser).filter((kind) => CASE_BADGE_SQL[kind.id] !== undefined);
    if (kinds.length === 0) return "";
    const client = clientOf(adminforth);
    const counts = await Promise.all(kinds.map((kind) => counted(kind.id, countOf(client, CASE_BADGE_SQL[kind.id]!))));
    return shown(counts.reduce((sum, count) => sum + count, 0));
  };
}

// Failed in the last day, and every queued payout of an asset the treasury cannot fund (the shortfall's own rule).
export function payoutsBadge() {
  return async (adminUser: unknown, adminforth: unknown): Promise<string> => {
    if (!sessionCan(adminUser, "withdrawals:list")) return "";
    const client = clientOf(adminforth);
    const query = async (sql: string, params: unknown[] = []) => (await client.query(sql, params)).rows;
    const [failed, waiting] = await Promise.all([
      counted("failed payouts", countOf(client, FAILED_PAYOUTS_SQL)),
      // What a payout can take is a balance: only for a viewer who may read balances.
      sessionCan(adminUser, "custom:balances.read")
        ? counted("waiting payouts", async () =>
            (await readShortfalls(query)).reduce((sum, item) => sum + item.queued_count, 0),
          )
        : 0,
    ]);
    return shown(failed + waiting);
  };
}

export function networksBadge(mode: DeploymentMode) {
  return async (adminUser: unknown, adminforth: unknown): Promise<string> => {
    if (!sessionCan(adminUser, "blockchains:list")) return "";
    return shown(await counted("networks", countOf(clientOf(adminforth), NETWORKS_BEHIND_SQL, [mode === "mainnet"])));
  };
}
