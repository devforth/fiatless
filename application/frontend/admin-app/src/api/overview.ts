import express from "express";
import AdminForth from "adminforth";
import { sessionCan } from "../permissions.js";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { addExactDecimals, isPositiveExactDecimal, multiplyExactDecimals } from "../../custom/shared/exactDecimal.js";
import { RECEIVE_KEY, type Shortfall } from "../../custom/shared/treasuryReceive.js";
import { PAYOUT_WAITING_CODES } from "../../custom/shared/withdrawalState.js";
import { SYMBOL_SQL } from "../resources/withdrawals.js";
import { isUuid } from "./fiatless.js";
import { ledgerBalances, send, treasuryNetworks } from "./publicApi.js";
import { READ_MODES_SQL } from "./networks.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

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
     AND w.derivation_index = 0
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
    JOIN public.wallets AS w
      ON w.meta_id = m.id
     AND w.derivation_index = 0
    JOIN public.xrpl_account_reserves AS r
      ON r.blockchain_id = m.blockchain_id
     AND r.account_address = w.address
`;

// A retry is not a state change: age comes from the recorded event time. Failures stay listed for a week. The unit is
// the asset's coin, for any viewer and any asset (Home's own symbols need the balances key and a held or catalogued asset).
// A Tron or EVM lane names a payout the treasury cannot fund on its asset's headroom row (resources/withdrawals.ts).
export const ATTENTION_SQL = `
  SELECT pending.*, chain.name AS chain_name, chain.network, asset.symbol
    FROM (
      SELECT id, blockchain_id, chain_asset_id, status, failure_code,
             CASE WHEN status = 'queued' AND EXISTS (
                    SELECT 1 FROM public.treasury_payout_headroom AS headroom
                     WHERE headroom.blockchain_id = payout.blockchain_id
                       AND headroom.chain_asset_id = payout.chain_asset_id
                       AND payout.amount > headroom.fundable AND payout.amount <= headroom.covered
                       AND headroom.read_at > clock_timestamp() - interval '5 minutes')
                  THEN 'treasury_funds_insufficient' ELSE last_error END AS last_error,
             tx_hash, amount::text AS amount, external_id,
             CASE WHEN status IN ('broadcast', 'confirming') THEN broadcast_at
                  WHEN status = 'signing' THEN lease_acquired_at
                  WHEN status = 'failed' THEN updated_at
                  ELSE created_at END AS waiting_since
        FROM public.withdrawals AS payout
       WHERE kind = 'payout' AND status IN ('queued', 'signing', 'broadcast', 'confirming', 'failed')
    ) AS pending
    JOIN public.blockchains AS chain ON chain.id = pending.blockchain_id
    LEFT JOIN public.chain_asset_symbols AS asset ON asset.chain_asset_id = pending.chain_asset_id
   WHERE (pending.status = 'failed' AND pending.waiting_since > now() - interval '7 days')
      OR (pending.status <> 'failed' AND pending.waiting_since <= now() - interval '30 minutes')
   ORDER BY pending.waiting_since, pending.id
`;

// The payouts waiting for an operator's approval, and the oldest request among them (idx_withdrawals_needs_approval).
export const APPROVAL_SQL = `
  SELECT count(*)::int AS waiting, min(created_at) AS oldest
    FROM public.withdrawals
   WHERE kind = 'payout' AND status = 'needs_approval'
`;

// The codes a payout lane stamps on a queued payout the treasury cannot fund (custom/shared/withdrawalState.ts WAITING).
export const TREASURY_FUNDS_CODES = [
  "treasury_funds_insufficient",
  "treasury_reserve_insufficient",
  "treasury_rent_exempt_minimum_insufficient",
];

// Every queued payout of an asset some of whose payouts wait for treasury funds: the whole queue draws on it.
export const QUEUED_SQL = `
  SELECT payout.blockchain_id, payout.chain_asset_id, count(*)::int AS queued_count, sum(payout.amount)::text AS queued
    FROM public.withdrawals AS payout
    LEFT JOIN public.treasury_payout_headroom AS headroom
      ON headroom.blockchain_id = payout.blockchain_id AND headroom.chain_asset_id = payout.chain_asset_id
     AND headroom.read_at > clock_timestamp() - interval '5 minutes'
   WHERE payout.kind = 'payout' AND payout.status = 'queued'
   GROUP BY 1, 2
  HAVING bool_or(payout.last_error = ANY ($1::text[])
                 OR (payout.amount > headroom.fundable AND payout.amount <= headroom.covered))
`;

// Home's Latest: the newest six of each kind on this mode's networks ($1; an EVM network added in the settings is
// always this mode's). No address, hash or destination: the list is read by every Home viewer, whatever its field keys.
export const LATEST_NETWORKS_SQL = `
  SELECT id, name AS chain_name, network FROM public.blockchains WHERE network = 'EVM' OR (network = 'MAINNET') = $1::boolean
`;

export const LATEST_PAYMENTS_SQL = `
  SELECT id, blockchain_id, symbol, amount::text AS amount, state, event_time AS at
    FROM public.customer_payments
   WHERE blockchain_id = ANY ($1::uuid[])
   ORDER BY event_time DESC
   LIMIT 6
`;

// In idx_withdrawals_listing's order (created_at DESC, id DESC, payouts alone), so the newest six come off the index.
export const LATEST_PAYOUTS_SQL = `
  SELECT id, blockchain_id, chain_asset_id, status, amount::text AS amount,
         CASE WHEN status = 'queued' AND EXISTS (
                SELECT 1 FROM public.treasury_payout_headroom AS headroom
                 WHERE headroom.blockchain_id = payout.blockchain_id
                   AND headroom.chain_asset_id = payout.chain_asset_id
                   AND payout.amount > headroom.fundable AND payout.amount <= headroom.covered
                   AND headroom.read_at > clock_timestamp() - interval '5 minutes')
              THEN 'treasury_funds_insufficient' ELSE last_error END AS last_error,
         created_at AS at
    FROM public.withdrawals AS payout
   WHERE kind = 'payout' AND blockchain_id = ANY ($1::uuid[])
   ORDER BY created_at DESC, id DESC
   LIMIT 6
`;

// Each treasury's newest own movements: not a payout's, not a transaction's that moved money at a customer address (a
// sweep, or the coins one was given). Twenty per treasury, by idx_wallet_movements_wallet_time; no address or hash.
// shortcut: a payout's debit lists until the confirmation worker links it (seconds); a match by hash needs an index.
export const LATEST_TREASURY_SQL = `
  SELECT movement.id, movement.blockchain_id, movement.symbol, movement.wallet_amount::text AS amount, movement.state,
         movement.event_time AS at
    FROM public.wallet_meta AS meta
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
   CROSS JOIN LATERAL (
         SELECT own.id, own.blockchain_id, own.symbol, own.wallet_amount, own.state, own.event_time, own.chain_transaction_id
           FROM public.wallet_transactions AS own
          WHERE own.wallet_id = treasury.id
          ORDER BY own.event_time DESC
          LIMIT 20) AS movement
   WHERE meta.blockchain_id = ANY ($1::uuid[])
     AND NOT EXISTS (SELECT 1 FROM public.withdrawals AS payout WHERE payout.chain_transaction_id = movement.chain_transaction_id)
     AND NOT EXISTS (SELECT 1 FROM public.wallet_transactions AS other
                       JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = other.wallet_id
                      WHERE other.chain_transaction_id = movement.chain_transaction_id)
   ORDER BY movement.event_time DESC, movement.id
   LIMIT 6
`;

export const LATEST_LIMIT = 6;

type Query = (sql: string, params?: unknown[]) => Promise<Record<string, unknown>[]>;

// Queued payouts above what a payout can take now (the backend's payable). An asset its token or node refuses is
// held by that refusal, which a top-up does not lift.
export async function readShortfalls(query: Query): Promise<Shortfall[]> {
  const queued = await query(QUEUED_SQL, [TREASURY_FUNDS_CODES]);
  // Most reads find nothing waiting: the treasury overview is asked only when something is.
  if (queued.length === 0) return [];
  const networks = await treasuryNetworks();
  const assets = new Map(
    networks.flatMap((network) => network.assets.map((asset) => [asset.asset_id, asset] as const)),
  );
  return queued.flatMap((row) => {
    const asset = assets.get(String(row.chain_asset_id));
    if (!asset || asset.transfer_refusal) return [];
    const shortfall = addExactDecimals(row.queued, multiplyExactDecimals(asset.payable, "-1"));
    if (!isPositiveExactDecimal(shortfall)) return [];
    return [
      {
        network_id: String(row.blockchain_id),
        asset_id: asset.asset_id,
        symbol: asset.symbol,
        queued: String(row.queued),
        queued_count: Number(row.queued_count),
        payable: asset.payable,
        shortfall,
      },
    ];
  });
}

export function initOverviewApi(app: express.Application, admin: AdminForth, mode: AdminRuntimeMode) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows;
  // DB errors can name columns and roles: log the cause, show the operator a state.
  const failed = (what: string, error: unknown) => console.error(`overview ${what} query failed: ${reasonOf(error)}`);
  const optional = (what: string, sql: string) =>
    query(sql).catch((error: unknown) => {
      failed(what, error);
      return null;
    });

  // These ride this read (same key); a failure of one is that part unknown, not unknown balances. No arriving: no page
  // shows it, and summing customer_payments costs seconds at airdrop scale (console_views_scale_test.go).
  route(app, admin, {
    method: "get",
    path: "/overview/treasury",
    key: "custom:balances.read",
    handle: async ({ res }) => {
      try {
        const [treasuries, checkpoints, reserves] = await Promise.all([
          query(TREASURY_SQL),
          query(CHECKPOINT_SQL),
          optional("reserves", RESERVES_SQL),
        ]);
        res.json({ treasuries, checkpoints, reserves });
      } catch (error: unknown) {
        failed("treasury", error);
        res.status(503).json({ error: "Treasury balances are unavailable" });
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/overview/attention",
    key: "withdrawals:list",
    handle: async ({ req, res }) => {
      try {
        // The shortfall names what a payout can take, a balance: unknown (null) without that key or when unreadable.
        const [withdrawals, shortfalls, [approval], readModes] = await Promise.all([
          query(ATTENTION_SQL),
          sessionCan(req.adminUser, "custom:balances.read")
            ? readShortfalls(query).catch((error: unknown) => {
                failed("shortfall", error);
                return null;
              })
            : null,
          query(APPROVAL_SQL),
          // Home's warning of a network on a small node plan; an unreadable one shows none.
          optional("read modes", READ_MODES_SQL),
        ]);
        // A waiting code says why a payout waits; other text can quote a node's URL and stays on the payout's page.
        const named = withdrawals.map((row: Record<string, unknown>) => ({
          ...row,
          last_error: PAYOUT_WAITING_CODES.includes(String(row.last_error)) ? row.last_error : null,
        }));
        res.json({
          withdrawals: named,
          shortfalls,
          approval: approval ?? null,
          can_top_up: sessionCan(req.adminUser, RECEIVE_KEY),
          read_modes: readModes ?? [],
        });
      } catch (error: unknown) {
        failed("attention", error);
        res.status(503).json({ error: "Payouts are unavailable" });
      }
    },
  });

  // One kind per route, so each answers to its own list key; a field is named here, never passed through.
  const LATEST_SQL = { payments: LATEST_PAYMENTS_SQL, payouts: LATEST_PAYOUTS_SQL, treasury: LATEST_TREASURY_SQL };
  const latest =
    (kind: keyof typeof LATEST_SQL) =>
    async ({ res }: { res: express.Response }) => {
      try {
        const networks: Record<string, unknown>[] = await query(LATEST_NETWORKS_SQL, [mode === "mainnet"]);
        const named = new Map(networks.map((row) => [String(row.id), row]));
        const rows: Record<string, unknown>[] =
          named.size === 0 ? [] : await query(LATEST_SQL[kind], [[...named.keys()]]);
        const symbols = new Map<string, unknown>();
        if (kind === "payouts" && rows.length > 0) {
          const assets: Record<string, unknown>[] = await query(SYMBOL_SQL, [
            [...new Set(rows.map((row) => String(row.chain_asset_id)))],
          ]);
          for (const asset of assets) {
            symbols.set(String(asset.id), asset.symbol);
          }
        }
        res.json({
          [kind]: rows.slice(0, LATEST_LIMIT).map((row) => ({
            id: row.id,
            network_id: row.blockchain_id,
            chain_name: named.get(String(row.blockchain_id))?.chain_name ?? null,
            network: named.get(String(row.blockchain_id))?.network ?? null,
            symbol: (kind === "payouts" ? symbols.get(String(row.chain_asset_id)) : row.symbol) ?? null,
            amount: row.amount,
            state: kind === "payouts" ? row.status : row.state,
            waiting_for_funds:
              kind === "payouts" && row.status === "queued" && TREASURY_FUNDS_CODES.includes(String(row.last_error)),
            at: row.at,
          })),
        });
      } catch (error: unknown) {
        failed(`latest ${kind}`, error);
        res.status(503).json({ error: "The latest are unavailable" });
      }
    };
  route(app, admin, {
    method: "get",
    path: "/overview/latest/payments",
    key: "payments:list",
    handle: latest("payments"),
  });
  route(app, admin, {
    method: "get",
    path: "/overview/latest/payouts",
    key: "withdrawals:list",
    handle: latest("payouts"),
  });
  // The treasury's own money moving: Home's balances key.
  route(app, admin, {
    method: "get",
    path: "/overview/latest/treasury",
    key: "custom:balances.read",
    handle: latest("treasury"),
  });

  // Ledger side, one network per call; a failure is unknown for that network only, never zero or agreement.
  route(app, admin, {
    method: "get",
    path: "/overview/ledger",
    key: "custom:balances.read",
    parse: (req) =>
      isUuid(req.query.network_id) ? { ok: true, value: req.query.network_id } : refused("Not a network id"),
    handle: async ({ res, value }) => send(res, await ledgerBalances(value)),
  });
}
