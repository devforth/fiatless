import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";
import { TREASURY_FUNDING_SQL } from "./overview.js";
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

// LEFT JOINs: a treasury with no effects yet keeps its address, and ::text keeps an 18-decimal tail.
const TREASURY_SQL = `
  SELECT w.id                     AS wallet_id,
         m.main_wallet            AS address,
         chain.explorer_url,
         family.code              AS chain_code,
         b.chain_asset_id,
         b.symbol,
         b.standard,
         b.confirmed_amount::text AS confirmed_amount
    FROM public.wallet_meta AS m
    JOIN public.blockchains AS chain ON chain.id = m.blockchain_id
    JOIN public.chains AS family ON family.id = chain.chain_id
    LEFT JOIN public.wallets AS w ON w.meta_id = m.id AND w.address = m.main_wallet
    LEFT JOIN public.wallet_asset_balances AS b ON b.wallet_id = w.id
   WHERE m.blockchain_id = $1
   ORDER BY (b.standard <> 'native'), b.symbol
`;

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
          // Funding is null when unreadable: the page says so rather than implying every top-up counts.
          const [{ rows }, funding] = await Promise.all([
            client().query(TREASURY_SQL, [networkId]),
            client().query(TREASURY_FUNDING_SQL, [networkId]).then(
              (answer: { rows: unknown[] }) => answer.rows,
              (error: unknown) => {
                console.error(`treasury funding query failed: ${error instanceof Error ? error.message : String(error)}`);
                return null;
              },
            ),
          ]);
          const first = rows[0] as Record<string, unknown> | undefined;
          res.json({
            wallet_id: first?.wallet_id ?? null,
            address: first && sessionCan(req.adminUser, "field:wallets.address") ? first.address : null,
            explorer_url: first?.explorer_url ?? null,
            chain_code: first?.chain_code ?? null,
            balances: rows
              .filter((row: Record<string, unknown>) => row.chain_asset_id)
              .map(({ chain_asset_id, symbol, standard, confirmed_amount }: Record<string, unknown>) => ({ chain_asset_id, symbol, standard, confirmed_amount })),
            funding,
          });
        } catch (error: unknown) {
          unavailable(res, "Treasury", error);
        }
      }),
    ),
  );
}
