import express from "express";
import AdminForth from "adminforth";
import { sessionCan } from "../permissions.js";
import { isUuid } from "./fiatless.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

export const CUSTOMER_SQL = `SELECT 1 FROM public.deposit_wallets WHERE id = $1::uuid`;

// Each coin the network takes deposits in, and any other the address holds: arriving, and there before a sweep moves it.
export const ASSETS_SQL = `
  SELECT asset.chain_asset_id, coin.symbol,
         trim_scale(COALESCE(balance.pending_amount, 0))::text AS pending,
         trim_scale(COALESCE(balance.confirmed_amount, 0))::text AS balance
    FROM public.deposit_wallets AS deposit
    JOIN public.chain_asset_deployments AS asset ON asset.blockchain_id = deposit.blockchain_id
    JOIN public.coins AS coin ON coin.id = asset.coin_id
    LEFT JOIN public.wallet_asset_balances AS balance
      ON balance.wallet_id = deposit.wallet_id AND balance.chain_asset_id = asset.chain_asset_id
   WHERE deposit.id = $1::uuid AND (asset.deposit_enabled OR balance.chain_asset_id IS NOT NULL)
   ORDER BY coin.symbol, asset.chain_asset_id
`;

// Confirmed payments per asset and UTC day of their block from $2 on, the time Payments filters on, so a day's bar
// counts what its list shows. A reverted payment is not confirmed, so it counts nowhere.
export const RECEIVED_SQL = `
  SELECT (payment.event_time AT TIME ZONE 'UTC')::date::text AS day, payment.chain_asset_id, payment.symbol,
         trim_scale(sum(payment.amount))::text AS amount, count(*)::int AS deposits
    FROM public.customer_payments AS payment
   WHERE payment.deposit_wallet_id = $1::uuid AND payment.state = 'confirmed'
     AND payment.event_time >= $2::timestamptz
   GROUP BY 1, payment.chain_asset_id, payment.symbol
   ORDER BY 1, payment.symbol
`;

export const RANGES = [7, 30, 90] as const;

/** The UTC days of a range ending today, oldest first, as YYYY-MM-DD. */
export function rangeDays(days: number, now = new Date()): string[] {
  const today = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate());
  return Array.from({ length: days }, (_, k) =>
    new Date(today - (days - 1 - k) * 86_400_000).toISOString().slice(0, 10),
  );
}

type Received = { day: string; chain_asset_id: string; symbol: string | null; amount: string; deposits: number };

/** Each asset's amount and payments per day, every day of the range present, empty ones as zero. */
export function dailySeries(days: string[], rows: Received[]) {
  const at = new Map(days.map((day, k) => [day, k]));
  const assets = new Map<string, { chain_asset_id: string; symbol: string; amounts: string[]; payments: number[] }>();
  for (const row of rows) {
    const k = at.get(row.day);
    if (k === undefined) continue;
    const asset = assets.get(row.chain_asset_id) ?? {
      chain_asset_id: row.chain_asset_id,
      symbol: String(row.symbol ?? ""),
      amounts: days.map(() => "0"),
      payments: days.map(() => 0),
    };
    asset.amounts[k] = row.amount;
    asset.payments[k] = Number(row.deposits);
    assets.set(row.chain_asset_id, asset);
  }
  return { days, received: [...assets.values()].sort((a, b) => a.symbol.localeCompare(b.symbol)) };
}

/** One customer address's assets now, and its daily payments. */
export function initCustomerAssetsApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/deposit-wallets/:id/assets",
    key: "deposit_wallets:show",
    parse: (req) => {
      const id = String(req.params.id ?? "");
      const range = Number(req.query.days ?? 30);
      return isUuid(id) && RANGES.includes(range as (typeof RANGES)[number])
        ? { ok: true, value: { id, range } }
        : refused("Not a customer address id, or not a range of 7, 30 or 90 days");
    },
    handle: async ({ req, res, value: { id, range } }) => {
      try {
        const client = admin.resource("deposit_wallets").dataConnector.client;
        const customer = await client.query(CUSTOMER_SQL, [id]);
        if (!customer.rows[0]) {
          res.status(404).json({ error: "Customer not found" });
          return;
        }
        const days = rangeDays(range);
        const [assets, received] = await Promise.all([
          client.query(ASSETS_SQL, [id]),
          sessionCan(req.adminUser, "payments:list") ? client.query(RECEIVED_SQL, [id, `${days[0]}T00:00:00Z`]) : null,
        ]);
        res.json({ assets: assets.rows, series: received ? dailySeries(days, received.rows) : null });
      } catch (error) {
        console.error(`customer assets query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The customer's assets are unavailable" });
      }
    },
  });
}
