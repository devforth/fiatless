import express from "express";
import AdminForth from "adminforth";
import { addExactDecimals, canonicalExactDecimal, multiplyExactDecimals } from "../../custom/shared/exactDecimal.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

// Each treasury's holdings over the last 7, 30 or 90 UTC days, rebuilt back from its custody reading by its movements:
// the reading is the last point, so the series ends at the figure Home shows. treasury_custody keeps only that reading.
export const HOLDING_RANGES = [7, 30, 90] as const;

// The window ($1, its first movement's instant) needs only its own movements: they are all kept when the live scanner
// has scanned past the reading, is not halted, has passed, skipped or re-anchored over nothing since $1, and either
// tracked the treasury before the window (it is provisioned after the treasury, so from its first block on) or the
// treasury's history was walked whole. An EVM treasury that has paid out never completes that walk, and still charts.
// An asset with no reading, or a treasury with no wallet to keep its movements, has no series: nothing anchors it.
export const HOLDINGS_SQL = `
  SELECT custody.blockchain_id, custody.chain_asset_id, deployment.coin_id,
         custody.treasury_balance::text AS amount, custody.read_at,
         COALESCE((point.created_at <= $1::timestamptz OR meta.history_sync_status = 'completed')
                  AND point.halted_at IS NULL
                  AND point.next_position > custody.position
                  AND NOT EXISTS (
                      SELECT 1 FROM public.audit_events AS passed
                       WHERE passed.target_type = 'chain_sync_checkpoint' AND passed.target_id = point.id::text
                         AND passed.occurred_at >= $1::timestamptz
                         AND passed.action IN ('chain_sync_checkpoint.reanchor', 'chain_sync_checkpoint.pass_untraceable',
                                               'chain_sync_checkpoint.skip_unreadable')),
                  false) AS covered
    FROM public.treasury_custody AS custody
    JOIN public.wallet_meta AS meta ON meta.blockchain_id = custody.blockchain_id
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
    LEFT JOIN public.chain_asset_deployments AS deployment ON deployment.chain_asset_id = custody.chain_asset_id
    LEFT JOIN public.chain_sync_checkpoints AS point
      ON point.blockchain_id = custody.blockchain_id AND point.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
   ORDER BY custody.blockchain_id, custody.chain_asset_id
`;

// How many of each treasury's movements fall on each UTC day from $1 to $2, by block time, as its Transactions list
// counts them: a day's mark opens exactly these.
export const TREASURY_COUNTS_SQL = `
  SELECT meta.blockchain_id AS network_id, movement.chain_asset_id AS asset_id,
         to_char(movement.event_time AT TIME ZONE 'UTC', 'YYYY-MM-DD') AS day, count(*)::int AS transactions
    FROM public.wallet_meta AS meta
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
    JOIN public.wallet_transactions AS movement ON movement.wallet_id = treasury.id
   WHERE movement.event_time >= $1::date::timestamp AT TIME ZONE 'UTC'
     AND movement.event_time < ($2::date + 1)::timestamp AT TIME ZONE 'UTC'
   GROUP BY 1, 2, 3
`;

// Each coin's daily closes from day $2 to day $3, and its last one before $2, which the first days carry forward.
export const CLOSES_SQL = `
  SELECT daily.coin_id AS coin, daily.day::text AS day, daily.price::text AS price
    FROM public.market_rate_daily AS daily
   WHERE daily.coin_id = ANY($1::uuid[]) AND daily.day BETWEEN $2::date AND $3::date
  UNION ALL
  SELECT earlier.coin_id, earlier.day::text, earlier.price::text
    FROM unnest($1::uuid[]) AS coin (id)
   CROSS JOIN LATERAL (
         SELECT daily.coin_id, daily.day, daily.price FROM public.market_rate_daily AS daily
          WHERE daily.coin_id = coin.id AND daily.day < $2::date
          ORDER BY daily.day DESC LIMIT 1) AS earlier
`;

// What each treasury asset moved per UTC day from $1, in blocks up to its reading, which already holds them. A
// movement with no time or no block cannot be placed: its day is NULL.
export const HOLDING_MOVES_SQL = `
  SELECT custody.blockchain_id, custody.chain_asset_id,
         CASE WHEN movement.block_position IS NOT NULL
              THEN to_char(movement.event_time AT TIME ZONE 'UTC', 'YYYY-MM-DD') END AS day,
         sum(movement.wallet_amount)::text AS amount
    FROM public.treasury_custody AS custody
    JOIN public.wallet_meta AS meta ON meta.blockchain_id = custody.blockchain_id
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
    JOIN public.wallet_transactions AS movement
      ON movement.wallet_id = treasury.id AND movement.chain_asset_id = custody.chain_asset_id
   WHERE (movement.block_position IS NULL OR movement.block_position <= custody.position)
     AND (movement.event_time IS NULL OR movement.event_time >= $1)
   GROUP BY 1, 2, 3
`;

type Row = Record<string, unknown>;

/** The count UTC dates ending today, oldest first. */
export function holdingDays(now: number, count: number): string[] {
  const today = Math.floor(now / 86_400_000) * 86_400_000;
  return Array.from({ length: count }, (_, at) =>
    new Date(today - (count - 1 - at) * 86_400_000).toISOString().slice(0, 10),
  );
}

// The holding at each day's end: the reading, less what moved on later days. A later-dated movement in a block the
// reading holds is today's, so the last point is the reading itself.
export function holdingSeries(reading: Row, moves: Row[], days: string[]): string[] | null {
  if (reading.covered !== true) return null;
  const today = days[days.length - 1];
  const mine = moves.filter(
    (move) => move.blockchain_id === reading.blockchain_id && move.chain_asset_id === reading.chain_asset_id,
  );
  if (mine.some((move) => typeof move.day !== "string")) return null;
  return days.map((day) =>
    mine
      .filter((move) => (String(move.day) > today ? today : String(move.day)) > day)
      .reduce(
        (held, move) => addExactDecimals(held, multiplyExactDecimals(move.amount, "-1")),
        canonicalExactDecimal(reading.amount),
      ),
  );
}

export function initHoldingsApi(app: express.Application, admin: AdminForth) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Row[];

  route(app, admin, {
    method: "get",
    path: "/holdings",
    key: "custom:balances.read",
    parse: (req) => {
      const days = Number(req.query.days ?? 30);
      return HOLDING_RANGES.includes(days as (typeof HOLDING_RANGES)[number])
        ? { ok: true, value: days }
        : refused("Days must be 7, 30 or 90");
    },
    handle: async ({ res, value }) => {
      const days = holdingDays(Date.now(), value);
      try {
        // The first day's own movements change no point: they are before its end.
        const from = `${days[1]}T00:00:00Z`;
        const [readings, moves, counts] = await Promise.all([
          query(HOLDINGS_SQL, [from]),
          query(HOLDING_MOVES_SQL, [from]),
          query(TREASURY_COUNTS_SQL, [days[0], days[days.length - 1]]),
        ]);
        const coins = [...new Set(readings.map((reading) => reading.coin_id).filter((id) => typeof id === "string"))];
        const closes = coins.length ? await query(CLOSES_SQL, [coins, days[0], days[days.length - 1]]) : [];
        res.json({
          days,
          holdings: readings.map((reading) => {
            const amounts = holdingSeries(reading, moves, days);
            return {
              network_id: reading.blockchain_id,
              asset_id: reading.chain_asset_id,
              coin: reading.coin_id ?? null,
              read_at: reading.read_at,
              provable: amounts !== null,
              amounts,
            };
          }),
          closes,
          counts,
        });
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, show a state.
        console.error(`holdings query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Holdings are unavailable" });
      }
    },
  });
}
