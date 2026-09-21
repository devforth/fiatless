import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";
import { sessionCan } from "../permissions.js";

/**
 * Independent, uncached sources for the overview's treasury and work queues.
 *
 * The page answers one question — how much can this operator pay out on each
 * chain right now — and that question has two independent sources which must
 * stay independent: what the chain says is at the treasury address, and what
 * the ledger says is owned. custom/overviewReconcile.ts decides what
 * may be printed when they disagree; these routes only fetch, and neither one
 * ever substitutes for the other.
 *
 * Every route requires `wallets:show` and uses `no-store`; work queues also
 * require their own resource's list grant. Cached money has the wrong as-of time.
 */

/** The chain side: one row per asset at each chain's own treasury address. */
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

/** Only completed, active deposit wallets belong to this population. */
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

// Retry updates are not state transitions. Use the recorded event timestamp
// where one exists, and explicitly name request/case age where it does not.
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

// Match readiness.go's timeout grace and heartbeat budget. These are recorded
// worker observations, not proof that a lane remains scheduled in this process.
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

/**
 * When each chain was last scanned, which is the as-of stamp every figure on
 * the page inherits. A balance without one is a claim about the present made
 * from data of unknown age.
 *
 * The live canonical stream only: a history backfill's checkpoint moves through
 * old blocks and would report a chain as freshly scanned while its live lane is
 * stalled. A chain with a treasury and NO row here is configured but not
 * composed in this process — the page says that rather than calling it stale.
 */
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

  /**
   * The chain side. A LEFT JOIN, deliberately: a treasury with no effects yet
   * returns one row with NULL amounts, which the page renders as "nothing seen
   * yet". That is a different statement from 0, which claims effects exist and
   * net out. An unresolved treasury also keeps its row, with a null wallet_id,
   * so the page can name the configuration fault instead of losing the chain.
   *
   * ::text on every amount because @adminforth/connector-postgres mutates the
   * global pg type parsers; without it a balance arrives as a JavaScript
   * Number and an 18-decimal token loses its tail on the way in.
   */
  app.get(
    `${CONSOLE_API_BASE}/overview/treasury`,
    admin.express.authorize(
      requireAction("wallets:show", async (req, res) => {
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
              // The admin DB role cannot read chain_asset_states. A null gate
              // is unknown; the separate sweeps/assets API can read it.
              sweep_enabled: null,
            })),
            checkpoints: checkpoints.rows,
          });
        } catch (error: unknown) {
          // The message can name columns and roles; the operator gets a state,
          // the log gets the cause.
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
      requireAction("wallets:show", async (req, res) => {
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
          read("wallets:show", "Treasury history failures", FAILED_HISTORY_SQL),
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

  /**
   * The ledger side, proxied with the service key, which holds `ledger:read`.
   * One network per call because that is the endpoint's own shape; the page
   * fans out and treats a failure on one network as UNKNOWN for that network
   * alone, never as zero and never as agreement.
   */
  app.get(
    `${CONSOLE_API_BASE}/overview/ledger`,
    admin.express.authorize(
      requireAction("wallets:show", async (req, res) => {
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
