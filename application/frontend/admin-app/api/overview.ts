import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { sessionCan } from "../permissions.js";
import { addExactDecimals, isPositiveExactDecimal, multiplyExactDecimals } from "../custom/exactDecimal.js";
import type { TreasuryNetwork } from "../custom/treasuryCount.js";
import { RECEIVE_KEY, type Shortfall } from "../custom/treasuryReceive.js";
import { PAYOUT_WAITING_CODES } from "../custom/withdrawalState.js";
import { CONSOLE_API_BASE, callFiatless, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";

// Home's reads. Every route is no-store: cached money has the wrong as-of time.
// ::text on every amount: the connector mutates pg's global parsers, and a Number would drop an 18-decimal tail.

// LEFT JOINs: an unresolved treasury keeps its row, and a network with nothing at the treasury has one row of NULLs.
export const TREASURY_SQL = `
  SELECT m.blockchain_id,
         chain.name                  AS chain_name,
         chain.network,
         family.code                 AS chain_code,
         w.id                        AS wallet_id,
         m.history_sync_status       AS treasury_history_sync_status,
         b.chain_asset_id,
         b.coin_code,
         b.symbol,
         b.standard,
         b.confirmed_amount::text    AS confirmed_amount,
         b.history_complete
    FROM public.wallet_meta AS m
    JOIN public.blockchains AS chain
      ON chain.id = m.blockchain_id
    JOIN public.chains AS family
      ON family.id = chain.chain_id
    LEFT JOIN public.wallets AS w
      ON w.meta_id = m.id
     AND w.address = m.main_wallet
    LEFT JOIN public.wallet_asset_balances AS b
      ON b.wallet_id = w.id
   ORDER BY chain.name, (b.standard <> 'native'), b.symbol
`;

// Live stream only: a history backfill's checkpoint would make a stalled chain look freshly scanned.
// Whether the scanner is failing, not last_error's text: the text stays on the checkpoint's own page.
export const CHECKPOINT_SQL = `
  SELECT blockchain_id,
         last_successful_scan_at,
         scanner_lag::text AS scanner_lag,
         scanner_stale,
         halted_at,
         last_error IS NOT NULL AS failing
    FROM public.chain_sync_checkpoints
   WHERE stream ~ '^live:[a-z0-9-]+:canonical:v1$'
`;

export const ARRIVING_SQL = `
  SELECT blockchain_id, chain_asset_id, symbol, sum(amount)::text AS amount
    FROM public.customer_payments
   WHERE state IN ('detected', 'confirming')
   GROUP BY 1, 2, 3
`;

// The XRPL treasury's observed account reserve in XRP, the floor its payout gate keeps.
const RESERVES_SQL = `
  SELECT m.blockchain_id,
         ((r.reserve_base_drops + r.owner_count::numeric * r.reserve_increment_drops) * 0.000001)::text AS reserve
    FROM public.wallet_meta AS m
    JOIN public.xrpl_account_reserves AS r
      ON r.blockchain_id = m.blockchain_id
     AND r.account_address = m.main_wallet
`;

// A retry is not a state change: age comes from the recorded event time. Failures stay listed for a week.
export const ATTENTION_SQL = `
  SELECT pending.*, chain.name AS chain_name, chain.network
    FROM (
      SELECT id, blockchain_id, chain_asset_id, status, failure_code, last_error, tx_hash, amount::text AS amount,
             CASE WHEN status IN ('broadcast', 'confirming') THEN broadcast_at
                  WHEN status = 'signing' THEN lease_acquired_at
                  WHEN status = 'failed' THEN updated_at
                  ELSE created_at END AS waiting_since
        FROM public.withdrawals
       WHERE status IN ('queued', 'signing', 'broadcast', 'confirming', 'failed')
    ) AS pending
    JOIN public.blockchains AS chain ON chain.id = pending.blockchain_id
   WHERE (pending.status = 'failed' AND pending.waiting_since > now() - interval '7 days')
      OR (pending.status <> 'failed' AND pending.waiting_since <= now() - interval '30 minutes')
   ORDER BY pending.waiting_since, pending.id
`;

// The codes a payout lane stamps on a queued payout the treasury cannot fund (custom/withdrawalState.ts WAITING).
export const TREASURY_FUNDS_CODES = [
  "treasury_funds_insufficient",
  "treasury_reserve_insufficient",
  "treasury_rent_exempt_minimum_insufficient",
];

// Every queued payout of an asset some of whose payouts wait for treasury funds: the whole queue draws on it.
export const QUEUED_SQL = `
  SELECT blockchain_id, chain_asset_id, count(*)::int AS queued_count, sum(amount)::text AS queued
    FROM public.withdrawals
   WHERE status = 'queued'
   GROUP BY 1, 2
  HAVING bool_or(last_error = ANY ($1::text[]))
`;

// One fixed path and no caller input: the service key behind callFiatless can also queue payouts.
export async function treasuryNetworks(): Promise<TreasuryNetwork[]> {
  const upstream = await callFiatless("/api/v1/admin/treasury", "GET");
  if (!upstream.ok) throw new Error(upstream.error);
  if (!upstream.response.ok) throw new Error(`the backend answered ${upstream.response.status}`);
  const { networks } = (await upstream.response.json()) as { networks?: unknown };
  if (!Array.isArray(networks)) throw new Error("the backend listed no networks");
  return networks as TreasuryNetwork[];
}

type Query = (sql: string, params?: unknown[]) => Promise<Record<string, unknown>[]>;

// Queued payouts above what a payout can take now (the backend's payable). An asset its token or node refuses is
// held by that refusal, which a top-up does not lift.
export async function readShortfalls(query: Query): Promise<Shortfall[]> {
  const queued = await query(QUEUED_SQL, [TREASURY_FUNDS_CODES]);
  // Most reads find nothing waiting: the treasury overview is asked only when something is.
  if (queued.length === 0) return [];
  const networks = await treasuryNetworks();
  const assets = new Map(networks.flatMap((network) => network.assets.map((asset) => [asset.asset_id, asset] as const)));
  return queued.flatMap((row) => {
    const asset = assets.get(String(row.chain_asset_id));
    if (!asset || asset.transfer_refusal) return [];
    const shortfall = addExactDecimals(row.queued, multiplyExactDecimals(asset.payable, "-1"));
    if (!isPositiveExactDecimal(shortfall)) return [];
    return [{
      network_id: String(row.blockchain_id), asset_id: asset.asset_id, symbol: asset.symbol, queued: String(row.queued),
      queued_count: Number(row.queued_count), payable: asset.payable, shortfall,
    }];
  });
}

export function initOverviewApi(app: express.Application, admin: AdminForth) {
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows;
  // DB errors can name columns and roles: log the cause, show the operator a state.
  const failed = (what: string, error: unknown) =>
    console.error(`overview ${what} query failed: ${error instanceof Error ? error.message : String(error)}`);
  const optional = (what: string, sql: string) =>
    query(sql).catch((error: unknown) => { failed(what, error); return null; });

  // These ride this read (same key); a failure of one is that part unknown, not unknown balances.
  app.get(
    `${CONSOLE_API_BASE}/overview/treasury`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const [treasuries, checkpoints, arriving, reserves] = await Promise.all([
            query(TREASURY_SQL),
            query(CHECKPOINT_SQL),
            optional("arriving", ARRIVING_SQL),
            optional("reserves", RESERVES_SQL),
          ]);
          res.json({ treasuries, checkpoints, arriving, reserves });
        } catch (error: unknown) {
          failed("treasury", error);
          res.status(503).json({ error: "Treasury balances are unavailable" });
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/overview/attention`,
    admin.express.authorize(
      requireAction("withdrawals:list", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          // The shortfall names what a payout can take, a balance: unknown (null) without that key or when unreadable.
          const [withdrawals, shortfalls] = await Promise.all([
            query(ATTENTION_SQL),
            sessionCan(req.adminUser, "custom:balances.read")
              ? readShortfalls(query).catch((error: unknown) => { failed("shortfall", error); return null; })
              : null,
          ]);
          // A waiting code says why a payout waits; other text can quote a node's URL and stays on the payout's page.
          const named = withdrawals.map((row: Record<string, unknown>) =>
            ({ ...row, last_error: PAYOUT_WAITING_CODES.includes(String(row.last_error)) ? row.last_error : null }));
          res.json({ withdrawals: named, shortfalls, can_top_up: sessionCan(req.adminUser, RECEIVE_KEY) });
        } catch (error: unknown) {
          failed("attention", error);
          res.status(503).json({ error: "Payouts are unavailable" });
        }
      }),
    ),
  );

  // Ledger side, one network per call; a failure is unknown for that network only, never zero or agreement.
  app.get(
    `${CONSOLE_API_BASE}/overview/ledger`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        const networkId = request(req).query.network_id;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/balances?network_id=${networkId}`, "GET");
      }),
    ),
  );
}
