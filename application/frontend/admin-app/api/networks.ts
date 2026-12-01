import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";
import { sessionCan } from "../permissions.js";

// Live stream only: a history backfill's checkpoint would make a stalled chain look freshly scanned.
// Positions are ::text: the connector would hand a bigint back as a lossy Number.
const CHECKPOINT_SQL = `
  SELECT id, blockchain_id,
         last_successful_scan_at,
         node_heads_observed_at,
         scanner_lag::text AS scanner_lag,
         scanner_stale,
         halted_at,
         halt_reason,
         next_position::text AS next_position,
         observed_position::text AS observed_position,
         safe_position::text AS safe_position,
         finalized_position::text AS finalized_position
    FROM public.chain_sync_checkpoints
   WHERE stream ~ '^live:[a-z0-9-]+:canonical:v1$'
`;

// One wallet_meta per network: its treasury history gates every sweep there.
const HISTORY_SQL = `
  SELECT blockchain_id,
         history_sync_status AS status,
         history_sync_failure_code AS failure_code
    FROM public.wallet_meta
`;

// Must match readiness.go's grace and heartbeat budget; a heartbeat row is an observation, not proof a lane still runs.
const LANES_SQL = `
  SELECT health.task_name,
         chain.id AS blockchain_id,
         CASE WHEN health.running_overdue THEN 'stalled'
              WHEN health.consecutive_failures > 0 THEN 'failed'
              ELSE 'stale' END AS status,
         health.consecutive_failures, health.last_error, health.last_success_at, health.last_failure_at
    FROM (
      SELECT task_health.*,
             state = 'running' AND last_started_at < now() - (timeout_seconds + 60) * interval '1 second' AS running_overdue,
             updated_at < now() - greatest(3 * cycle_delay_seconds + timeout_seconds, 60) * interval '1 second' AS heartbeat_overdue
        FROM public.task_health
    ) AS health
    LEFT JOIN public.blockchains AS chain
      ON health.task_name ~ '^canonical-evm-(live|confirmation|watchdog)-[0-9a-f-]{36}$'
     AND chain.id::text = right(health.task_name, 36)
   WHERE health.consecutive_failures > 0 OR health.running_overdue OR health.heartbeat_overdue
   ORDER BY health.task_name
`;

// The treasury's identity only; its money comes from GET /admin/api/treasury.
const TREASURY_SQL = `
  SELECT w.id           AS wallet_id,
         m.main_wallet  AS address,
         chain.explorer_url,
         family.code    AS chain_code
    FROM public.wallet_meta AS m
    JOIN public.blockchains AS chain ON chain.id = m.blockchain_id
    JOIN public.chains AS family ON family.id = chain.chain_id
    LEFT JOIN public.wallets AS w ON w.meta_id = m.id AND w.address = m.main_wallet
   WHERE m.blockchain_id = $1
`;

// A network's confirmed payments in (by block time) and confirmed payouts out (by completion) per UTC day and asset,
// from day $2 to day $3; a day with neither is absent. Exact sums as text; assets by their coin.
export const FLOW_SQL = `
  SELECT moved.day::text AS day,
         moved.chain_asset_id,
         asset.symbol,
         COALESCE(sum(moved.amount) FILTER (WHERE moved.came_in), 0)::text AS in_amount,
         count(*) FILTER (WHERE moved.came_in)::int AS payments,
         COALESCE(sum(moved.amount) FILTER (WHERE NOT moved.came_in), 0)::text AS out_amount,
         count(*) FILTER (WHERE NOT moved.came_in)::int AS payouts
    FROM (
      SELECT (payment.event_time AT TIME ZONE 'UTC')::date AS day, payment.chain_asset_id, payment.amount, true AS came_in
        FROM public.customer_payments AS payment
       WHERE payment.blockchain_id = $1::uuid AND payment.state = 'confirmed'
         AND payment.event_time >= $2::date::timestamp AT TIME ZONE 'UTC'
         AND payment.event_time < ($3::date + 1)::timestamp AT TIME ZONE 'UTC'
      UNION ALL
      SELECT (payout.completed_at AT TIME ZONE 'UTC')::date, payout.chain_asset_id, payout.amount, false
        FROM public.withdrawals AS payout
       WHERE payout.blockchain_id = $1::uuid AND payout.kind = 'payout' AND payout.status = 'confirmed'
         AND payout.completed_at >= $2::date::timestamp AT TIME ZONE 'UTC'
         AND payout.completed_at < ($3::date + 1)::timestamp AT TIME ZONE 'UTC'
    ) AS moved
    JOIN public.chain_asset_symbols AS asset ON asset.chain_asset_id = moved.chain_asset_id
   GROUP BY moved.day, moved.chain_asset_id, asset.symbol
   ORDER BY moved.day, asset.symbol, moved.chain_asset_id
`;

export const FLOW_DAYS = { fallback: 30, most: 90 } as const;

// The window's first and last UTC days, the last being now's.
export function flowWindow(days: number, now = new Date()): { from: string; to: string } {
  const day = (offset: number) =>
    new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - offset)).toISOString().slice(0, 10);
  return { from: day(days - 1), to: day(0) };
}

export function initNetworksApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("blockchains").dataConnector.client;
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (res: express.Response, label: string, error: unknown) => {
    console.error(`${label} query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: `${label} is unavailable` });
  };

  app.get(
    `${CONSOLE_API_BASE}/networks/status`,
    admin.express.authorize(
      requireAction("blockchains:list", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        // Worker errors can quote node URLs, so they keep the checkpoint list's own gate.
        const mayReadLanes = sessionCan(req.adminUser, "chain_sync_checkpoints:list");
        try {
          const [checkpoints, history, lanes] = await Promise.all([
            client().query(CHECKPOINT_SQL),
            client().query(HISTORY_SQL),
            mayReadLanes ? client().query(LANES_SQL) : null,
          ]);
          res.json({ checkpoints: checkpoints.rows, history: history.rows, lanes: lanes ? lanes.rows : null });
        } catch (error: unknown) {
          unavailable(res, "Network status", error);
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/networks/:networkId/flow`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        const request = req as unknown as express.Request;
        const networkId = request.params.networkId;
        const asked = request.query.days ?? String(FLOW_DAYS.fallback);
        const days = typeof asked === "string" && /^[1-9][0-9]?$/.test(asked) ? Number(asked) : 0;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        if (days < 1 || days > FLOW_DAYS.most) {
          res.status(400).json({ error: `Days must be a whole number from 1 to ${FLOW_DAYS.most}` });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        const { from, to } = flowWindow(days);
        try {
          const { rows } = await client().query(FLOW_SQL, [networkId, from, to]);
          res.json({ from, to, flow: rows });
        } catch (error: unknown) {
          unavailable(res, "Money in and out", error);
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/networks/:networkId/treasury`,
    admin.express.authorize(
      requireAction("wallets:show", async (req, res) => {
        const networkId = (req as unknown as express.Request).params.networkId;
        if (!isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await client().query(TREASURY_SQL, [networkId]);
          const first = rows[0] as Record<string, unknown> | undefined;
          res.json({
            wallet_id: first?.wallet_id ?? null,
            address: first && sessionCan(req.adminUser, "field:wallets.address") ? first.address : null,
            explorer_url: first?.explorer_url ?? null,
            chain_code: first?.chain_code ?? null,
          });
        } catch (error: unknown) {
          unavailable(res, "Treasury", error);
        }
      }),
    ),
  );
}
