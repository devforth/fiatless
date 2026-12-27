import express from "express";
import AdminForth from "adminforth";
import { isUuid } from "./fiatless.js";
import { refused, route, type Parsed } from "./route.js";
import { sessionCan } from "../permissions.js";
import { actorOf } from "../consoleAudit.js";
import { CHECK_PLAN_DOOR } from "../../custom/shared/readModes.js";
import { reasonOf } from "../logSafe.js";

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
export const HISTORY_SQL = `
  SELECT meta.id, meta.blockchain_id, root.last_index,
         meta.history_sync_status AS status,
         meta.history_sync_failure_code AS failure_code,
         meta.history_sync_failure_message AS failure_message,
         root.history_error AS retry_error
    FROM public.wallet_meta AS meta
    JOIN public.network_custody_roots AS root ON root.id = meta.id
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

// The transactions a scanner or a treasury's history walk cannot read and waits on, for a person to skip.
export const UNREADABLE_SQL = `
  SELECT blockchain_id, block_position::text AS position, block_hash AS block, tx_hash AS transaction, ours
    FROM public.unreadable_transactions_waiting
   ORDER BY block_position DESC, tx_hash
`;

// The networks whose node's plan refused full reads (node_read_modes); a row goes once full reads return. Who asked a
// check stays on the audit row.
export const READ_MODES_SQL = `
  SELECT mode.blockchain_id, chain.name AS network_name, chain.network, mode.credits_per_second, mode.reason,
         mode.check_requested_at
    FROM public.node_read_modes AS mode
    JOIN public.blockchains AS chain ON chain.id = mode.blockchain_id
   ORDER BY chain.name, mode.blockchain_id
`;

// The api checks the plan once no payout of the network is being sent, and clears the request.
const CHECK_PLAN_SQL = `
  UPDATE public.node_read_modes SET check_requested_at = clock_timestamp(), check_requested_by = $2
   WHERE blockchain_id = $1
  RETURNING blockchain_id
`;

// The treasury's identity only; its money comes from GET /admin/api/treasury.
const TREASURY_SQL = `
  SELECT w.id        AS wallet_id,
         w.address,
         chain.explorer_url,
         family.code AS chain_code
    FROM public.wallet_meta AS m
    JOIN public.blockchains AS chain ON chain.id = m.blockchain_id
    JOIN public.chains AS family ON family.id = chain.chain_id
    JOIN public.wallets AS w ON w.meta_id = m.id AND w.derivation_index = 0
   WHERE m.blockchain_id = $1
`;

// A network's confirmed payments in and confirmed payouts out per UTC day and asset, from day $2 to day $3, each by
// the time its list filters on (a payment's block time, a payout's creation), so a day's bar counts what its list
// shows; a day with neither is absent. Exact sums as text; assets by their coin. Dollars are each one's own rate as it
// confirmed, summed over those that have one; the rest are counted unpriced.
export const FLOW_SQL = `
  SELECT moved.day::text AS day,
         moved.chain_asset_id,
         asset.symbol,
         COALESCE(sum(moved.amount) FILTER (WHERE moved.came_in), 0)::text AS in_amount,
         count(*) FILTER (WHERE moved.came_in)::int AS payments,
         COALESCE(sum(moved.amount * rate.usd_rate) FILTER (WHERE moved.came_in), 0)::text AS in_usd,
         count(*) FILTER (WHERE moved.came_in AND rate.usd_rate IS NULL)::int AS payments_unpriced,
         COALESCE(sum(moved.amount) FILTER (WHERE NOT moved.came_in), 0)::text AS out_amount,
         count(*) FILTER (WHERE NOT moved.came_in)::int AS payouts,
         COALESCE(sum(moved.amount * rate.usd_rate) FILTER (WHERE NOT moved.came_in), 0)::text AS out_usd,
         count(*) FILTER (WHERE NOT moved.came_in AND rate.usd_rate IS NULL)::int AS payouts_unpriced
    FROM (
      SELECT (payment.event_time AT TIME ZONE 'UTC')::date AS day, payment.chain_asset_id, payment.chain_transaction_id,
             payment.amount, true AS came_in
        FROM public.customer_payments AS payment
       WHERE payment.blockchain_id = $1::uuid AND payment.state = 'confirmed'
         AND payment.event_time >= $2::date::timestamp AT TIME ZONE 'UTC'
         AND payment.event_time < ($3::date + 1)::timestamp AT TIME ZONE 'UTC'
      UNION ALL
      SELECT (payout.created_at AT TIME ZONE 'UTC')::date, payout.chain_asset_id, payout.chain_transaction_id,
             payout.amount, false
        FROM public.withdrawals AS payout
       WHERE payout.blockchain_id = $1::uuid AND payout.kind = 'payout' AND payout.status = 'confirmed'
         AND payout.created_at >= $2::date::timestamp AT TIME ZONE 'UTC'
         AND payout.created_at < ($3::date + 1)::timestamp AT TIME ZONE 'UTC'
    ) AS moved
    JOIN public.chain_asset_symbols AS asset ON asset.chain_asset_id = moved.chain_asset_id
    LEFT JOIN public.transaction_usd_rates AS rate
      ON rate.chain_transaction_id = moved.chain_transaction_id AND rate.chain_asset_id = moved.chain_asset_id
   GROUP BY moved.day, moved.chain_asset_id, asset.symbol
   ORDER BY moved.day, asset.symbol, moved.chain_asset_id
`;

// Each network's treasury wallet: the Transactions list's treasury scope reads their movements.
export const TREASURY_WALLETS_SQL = `
  SELECT meta.blockchain_id AS network_id, treasury.id AS wallet_id
    FROM public.wallet_meta AS meta
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
   ORDER BY meta.blockchain_id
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
    console.error(`${label} query failed: ${reasonOf(error)}`);
    res.status(503).json({ error: `${label} is unavailable` });
  };
  const networkOf = (value: unknown): Parsed<string> =>
    isUuid(value) ? { ok: true, value } : refused("Not a network id");

  route(app, admin, {
    method: "get",
    path: "/networks/status",
    key: "blockchains:list",
    handle: async ({ req, res }) => {
      // Worker errors can quote node URLs, so they keep the checkpoint list's own gate.
      const mayReadLanes = sessionCan(req.adminUser, "chain_sync_checkpoints:list");
      try {
        const [checkpoints, history, lanes, readModes, unreadable] = await Promise.all([
          client().query(CHECKPOINT_SQL),
          client().query(HISTORY_SQL),
          mayReadLanes ? client().query(LANES_SQL) : null,
          client().query(READ_MODES_SQL),
          client().query(UNREADABLE_SQL),
        ]);
        res.json({
          checkpoints: checkpoints.rows,
          history: history.rows,
          lanes: lanes ? lanes.rows : null,
          read_modes: readModes.rows,
          unreadable: unreadable.rows,
        });
      } catch (error: unknown) {
        unavailable(res, "Network status", error);
      }
    },
  });

  // Audit first, as at every console door: a check sends the one call cheap reads avoid, so who asked is recorded.
  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/check-plan",
    key: CHECK_PLAN_DOOR,
    parse: (req) => networkOf(req.params.networkId),
    audit: (networkId) => ({
      action: "blockchains.check_plan",
      targetType: "blockchain",
      targetId: networkId,
      after: { check_plan: true },
    }),
    handle: async ({ req, res, value }) => {
      try {
        const { rows } = await client().query(CHECK_PLAN_SQL, [value, actorOf(req.adminUser)]);
        if (rows.length === 0) {
          res.status(409).json({ error: "This network reads in full: there is no plan to check" });
          return;
        }
        res.json({ requested: true });
      } catch (error: unknown) {
        unavailable(res, "The plan check", error);
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/networks/:networkId/flow",
    key: "custom:balances.read",
    parse: (req) => {
      const network = networkOf(req.params.networkId);
      if (!network.ok) return network;
      const asked = req.query.days ?? String(FLOW_DAYS.fallback);
      const days = typeof asked === "string" && /^[1-9][0-9]?$/.test(asked) ? Number(asked) : 0;
      return days < 1 || days > FLOW_DAYS.most
        ? refused(`Days must be a whole number from 1 to ${FLOW_DAYS.most}`)
        : { ok: true, value: { networkId: network.value, days } };
    },
    handle: async ({ res, value }) => {
      const { from, to } = flowWindow(value.days);
      try {
        const { rows } = await client().query(FLOW_SQL, [value.networkId, from, to]);
        res.json({ from, to, flow: rows });
      } catch (error: unknown) {
        unavailable(res, "Money in and out", error);
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/treasury-wallets",
    key: "wallet_transactions:list",
    handle: async ({ res }) => {
      try {
        const { rows } = await client().query(TREASURY_WALLETS_SQL);
        res.json({ wallets: rows });
      } catch (error: unknown) {
        unavailable(res, "The treasury wallets", error);
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/networks/:networkId/treasury",
    key: "wallets:show",
    parse: (req) => networkOf(req.params.networkId),
    handle: async ({ req, res, value }) => {
      try {
        const { rows } = await client().query(TREASURY_SQL, [value]);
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
    },
  });
}
