import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";
import { sessionCan } from "../permissions.js";

// Chain and ledger figures are fetched independently and never substitute for each other; overviewReconcile.ts judges.
// Every route needs custom:balances.read and is no-store: cached money has the wrong as-of time.

const TREASURY_SQL = `
  SELECT m.blockchain_id,
         chain.name                  AS chain_name,
         chain.network,
         family.code                 AS chain_code,
         chain.explorer_url,
         m.id                        AS wallet_meta_id,
         m.history_sync_status       AS treasury_history_sync_status,
         m.history_sync_completed_at AS treasury_history_sync_completed_at,
         m.history_sync_failure_code AS treasury_history_sync_failure_code,
         w.id                        AS wallet_id,
         m.main_wallet               AS address,
         b.chain_asset_id,
         b.coin_code,
         b.symbol,
         b.asset_name,
         b.standard,
         b.decimals,
         b.confirmed_amount::text    AS confirmed_amount,
         b.pending_amount::text      AS pending_amount,
         b.last_activity_at,
         b.history_sync_status,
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

const UNSWEPT_SQL = `
  SELECT deposit.blockchain_id, balance.chain_asset_id, balance.coin_code,
         balance.symbol, balance.asset_name, balance.decimals,
         sum(balance.confirmed_amount)::text AS unswept_amount
    FROM public.deposit_wallets AS deposit
    JOIN public.wallet_asset_balances AS balance ON balance.wallet_id = deposit.wallet_id
   WHERE deposit.status = 'active'
     AND deposit.history_sync_status = 'completed'
     AND balance.history_complete
   GROUP BY deposit.blockchain_id, balance.chain_asset_id, balance.coin_code,
            balance.symbol, balance.asset_name, balance.decimals
   ORDER BY deposit.blockchain_id, balance.symbol
`;

const DEPOSIT_COUNTS_SQL = `
  SELECT blockchain_id, count(*)::text AS active_wallets,
         count(*) FILTER (WHERE history_sync_status <> 'completed')::text AS incomplete_wallets
    FROM public.deposit_wallets
   WHERE status = 'active'
   GROUP BY blockchain_id
`;

// A retry is not a state change: age comes from the recorded event time, or is labelled request/case age.
const WITHDRAWALS_SQL = `
  SELECT pending.*, chain.name AS chain_name, chain.network
    FROM (
      SELECT id, blockchain_id, chain_asset_id, status, amount::text AS amount,
             CASE WHEN status IN ('broadcast', 'confirming') THEN broadcast_at
                  WHEN status = 'signing' THEN lease_acquired_at
                  ELSE created_at END AS waiting_since,
             CASE WHEN status IN ('broadcast', 'confirming') THEN 'Since broadcast'
                  WHEN status = 'signing' THEN 'Since signing began'
                  ELSE 'Since requested' END AS age_basis
        FROM public.withdrawals
       WHERE status IN ('queued', 'signing', 'broadcast', 'confirming')
    ) AS pending
    JOIN public.blockchains AS chain ON chain.id = pending.blockchain_id
   WHERE pending.waiting_since <= now() - interval '30 minutes'
   ORDER BY pending.waiting_since, pending.id
`;

const RECONCILIATION_SQL = `
  SELECT pending.*, chain.name AS chain_name, chain.network
    FROM (
      SELECT id, blockchain_id, status, reason_code, attention_reason_code,
             CASE WHEN status = 'operator_attention' THEN attention_requested_at
                  WHEN status = 'running' THEN lease_acquired_at
                  ELSE created_at END AS waiting_since,
             CASE WHEN status = 'operator_attention' THEN 'Since attention requested'
                  WHEN status = 'running' THEN 'Since processing began'
                  ELSE 'Since case opened' END AS age_basis
        FROM public.outbound_reconciliation_cases
       WHERE status IN ('pending', 'retry', 'running', 'operator_attention')
    ) AS pending
    JOIN public.blockchains AS chain ON chain.id = pending.blockchain_id
   WHERE pending.waiting_since <= now() - interval '5 minutes'
   ORDER BY pending.waiting_since, pending.id
`;

const FAILED_HISTORY_SQL = `
  SELECT meta.id, meta.blockchain_id, chain.name AS chain_name, chain.network,
         meta.history_sync_status AS status,
         meta.history_sync_failure_code AS failure_code,
         NULL::timestamptz AS waiting_since,
         'Failure time not recorded'::text AS age_basis
    FROM public.wallet_meta AS meta
    JOIN public.blockchains AS chain ON chain.id = meta.blockchain_id
   WHERE meta.history_sync_status = 'failed'
   ORDER BY chain.name
`;

// Must match readiness.go's grace and heartbeat budget; a heartbeat row is an observation, not proof a lane still runs.
const LANES_SQL = `
  SELECT health.task_name AS id, health.task_name, health.state,
         chain.id AS blockchain_id,
         COALESCE(chain.name, 'Shared workers') AS chain_name,
         COALESCE(chain.network, '') AS network,
         CASE WHEN health.running_overdue THEN 'stalled'
              WHEN health.consecutive_failures > 0 THEN 'failed'
              ELSE 'stale' END AS status,
         CASE WHEN health.running_overdue THEN health.last_started_at
              WHEN health.consecutive_failures > 0 THEN COALESCE(health.last_success_at, health.created_at)
              ELSE health.updated_at END AS waiting_since,
         CASE WHEN health.running_overdue THEN 'Since this cycle started'
              WHEN health.consecutive_failures > 0 AND health.last_success_at IS NOT NULL THEN 'Since last successful cycle'
              WHEN health.consecutive_failures > 0 THEN 'Since first recorded cycle'
              ELSE 'Since last recorded heartbeat; current scheduling is unknown' END AS age_basis,
         health.consecutive_failures, health.last_error, health.last_success_at,
         health.last_failure_at, health.cycle_delay_seconds, health.timeout_seconds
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
   ORDER BY waiting_since, health.task_name
`;

// Live stream only: a history backfill's checkpoint would make a stalled chain look freshly scanned.
const CHECKPOINT_SQL = `
  SELECT blockchain_id,
         last_successful_scan_at,
         node_heads_observed_at,
         scanner_lag::text AS scanner_lag,
         scanner_stale,
         halted_at,
         halt_reason
    FROM public.chain_sync_checkpoints
   WHERE stream ~ '^live:[a-z0-9-]+:canonical:v1$'
`;

export function initOverviewApi(app: express.Application, admin: AdminForth) {
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;

  // LEFT JOIN: no effects yields NULL amounts ("nothing seen yet", not 0), and an unresolved treasury keeps its row.
  // ::text on every amount: the connector mutates pg's global parsers, and a Number would drop an 18-decimal tail.
  app.get(
    `${CONSOLE_API_BASE}/overview/treasury`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const client = admin.resource("wallets").dataConnector.client;
          const [treasuries, checkpoints] = await Promise.all([
            client.query(TREASURY_SQL),
            client.query(CHECKPOINT_SQL),
          ]);
          res.json({
            treasuries: treasuries.rows.map((row: Record<string, unknown>) => ({
              ...row,
              address: sessionCan(req.adminUser, "field:wallets.address") ? row.address : null,
              // The console's DB role cannot read chain_asset_states: null means unknown here.
              sweep_enabled: null,
            })),
            checkpoints: checkpoints.rows,
          });
        } catch (error: unknown) {
          // DB errors can name columns and roles: log the cause, show the operator a state.
          console.error(
            `overview treasury query failed: ${error instanceof Error ? error.message : String(error)}`,
          );
          res.status(503).json({ error: "Treasury balances are unavailable" });
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/overview/operations`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        const client = admin.resource("wallets").dataConnector.client;
        const read = async (permission: string, label: string, sql: string) => {
          if (!sessionCan(req.adminUser, permission)) {
            return { status: "not_permitted", rows: [], reason: `Your role does not hold ${permission}` };
          }
          try {
            return { status: "ok", rows: (await client.query(sql)).rows };
          } catch (error: unknown) {
            console.error(`overview ${label} query failed: ${error instanceof Error ? error.message : String(error)}`);
            return { status: "unavailable", rows: [], reason: `${label} are unavailable` };
          }
        };
        const [unswept, counts, withdrawals, reconciliation, history, lanes] = await Promise.all([
          read("deposit_wallets:list", "Deposit balances", UNSWEPT_SQL),
          read("deposit_wallets:list", "Deposit history counts", DEPOSIT_COUNTS_SQL),
          read("withdrawals:list", "Withdrawals", WITHDRAWALS_SQL),
          read("outbound_reconciliation_cases:list", "Reconciliation cases", RECONCILIATION_SQL),
          read("custom:balances.read", "Treasury history failures", FAILED_HISTORY_SQL),
          read("chain_sync_checkpoints:list", "Worker health", LANES_SQL),
        ]);
        res.json({
          deposits: {
            ...unswept,
            // An unread count must not look like zero excluded wallets.
            counts: counts.status === "ok" ? counts.rows : null,
            counts_status: counts.status,
            counts_reason: counts.reason ?? null,
          },
          withdrawals,
          reconciliation,
          history,
          lanes,
          sweeps: {
            status: "unavailable",
            rows: [],
            reason: "The console database role cannot read internal sweep backlog tables",
          },
        });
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
