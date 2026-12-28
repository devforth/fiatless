// The sidebar's counts, for the entries the viewer can see: AdminForth skips a hidden entry's badge.
// Every badge runs on each page load: one count per part, and a failed part is logged and counts nothing.
import { readShortfalls } from "./api/overview.js";
import { actionableKinds, type CaseKind } from "../custom/shared/caseKinds.js";
import type { DeploymentMode } from "../custom/shared/deploymentMode.js";
import { sessionCan } from "./permissions.js";
import { reasonOf } from "./logSafe.js";

type Client = { query(sql: string, params?: unknown[]): Promise<{ rows: Record<string, unknown>[] }> };
type Badged = { resource(id: string): { dataConnector: { client: Client } } };

// One count per kind, so a kind whose read fails drops out alone.
export const OUTGOING_CASES_SQL = `
  SELECT count(*)::int AS n FROM public.outbound_reconciliation_cases WHERE status IN ('operator_attention')
`;

export const OPEN_INCIDENTS_COUNT_SQL = `
  SELECT count(*)::int AS n FROM public.treasury_incidents WHERE acknowledged_at IS NULL
`;

export const OPEN_DEPOSIT_GAPS_SQL = `
  SELECT count(*)::int AS n FROM public.deposit_gaps WHERE status IN ('open')
`;

export const CASE_BADGE_SQL: Readonly<Record<CaseKind["id"], string>> = {
  outgoing: OUTGOING_CASES_SQL,
  treasury_incident: OPEN_INCIDENTS_COUNT_SQL,
  deposit_gap: OPEN_DEPOSIT_GAPS_SQL,
};

// When it failed is its completed_at (ck_withdrawals_terminal); updated_at moves on later writes. A payout waiting for
// approval waits for a person, whoever may approve it.
export const FAILED_PAYOUTS_SQL = `
  SELECT count(*)::int AS n FROM public.withdrawals
   WHERE kind = 'payout'
     AND (status = 'needs_approval' OR (status = 'failed' AND completed_at > now() - interval '24 hours'))
`;

// Held payments that wait for a person: the shop's answer, or an operator's approval. One a reorg took takes neither.
export const HELD_PAYMENTS_WAITING_SQL = `
  SELECT count(*)::int AS n
    FROM public.payment_holds AS hold
    JOIN public.chain_transactions AS payment ON payment.id = hold.chain_transaction_id
   WHERE hold.status IN ('waiting', 'needs_approval') AND payment.state <> 'reverted'
`;

// This mode's live scanners that are halted, failing or stale (an unknown staleness counts). An EVM network
// added in the settings ('EVM') is always this mode's.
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
  heldPayments: "Waiting for an answer",
  payouts: "Waiting for approval or funds, or failed in 24 h",
  networks: "Not up to date",
} as const;

const clientOf = (adminforth: unknown) => (adminforth as Badged).resource("wallets").dataConnector.client;
const shown = (total: number) => (total > 0 ? String(total) : "");

async function counted(what: string, read: () => Promise<number>): Promise<number> {
  try {
    return await read();
  } catch (error: unknown) {
    console.error(`${what} badge failed: ${reasonOf(error)}`);
    return 0;
  }
}

const countOf =
  (client: Client, sql: string, params: unknown[] = []) =>
  async () =>
    Number((await client.query(sql, params)).rows[0]?.n ?? 0);

export function casesBadge() {
  return async (adminUser: unknown, adminforth: unknown): Promise<string> => {
    const kinds = actionableKinds(adminUser);
    if (kinds.length === 0) return "";
    const client = clientOf(adminforth);
    const counts = await Promise.all(kinds.map((kind) => counted(kind.id, countOf(client, CASE_BADGE_SQL[kind.id]))));
    return shown(counts.reduce((sum, count) => sum + count, 0));
  };
}

// Failed in the last day, and every queued payout of an asset the treasury cannot fund (the shortfall's own rule).
export function payoutsBadge() {
  return async (adminUser: unknown, adminforth: unknown): Promise<string> => {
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

export function heldPaymentsBadge() {
  return async (_adminUser: unknown, adminforth: unknown): Promise<string> =>
    shown(await counted("held payments", countOf(clientOf(adminforth), HELD_PAYMENTS_WAITING_SQL)));
}

export function networksBadge(mode: DeploymentMode) {
  return async (_adminUser: unknown, adminforth: unknown): Promise<string> =>
    shown(await counted("networks", countOf(clientOf(adminforth), NETWORKS_BEHIND_SQL, [mode === "mainnet"])));
}
