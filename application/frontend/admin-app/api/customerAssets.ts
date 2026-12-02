import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { sessionCan } from "../permissions.js";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";

// What the address accepts: every asset its network takes deposits in, or the listed ones and any accepted since.
export const ACCEPTS_SQL = `
  SELECT deposit.accepts_all_assets AS all_assets,
         ARRAY(SELECT DISTINCT asked.symbol
                 FROM public.deposit_wallet_accepted_assets AS accepted
                 JOIN public.chain_asset_symbols AS asked ON asked.chain_asset_id = accepted.chain_asset_id
                WHERE accepted.deposit_wallet_id = deposit.id
                ORDER BY 1) AS symbols
    FROM public.deposit_wallets AS deposit
   WHERE deposit.id = $1::uuid
`;

// Each accepted asset now: arriving, and on the address before a sweep moves it.
export const ASSETS_SQL = `
  SELECT accepted.chain_asset_id, asked.symbol,
         trim_scale(COALESCE(balance.pending_amount, 0))::text AS pending,
         trim_scale(COALESCE(balance.confirmed_amount, 0))::text AS balance
    FROM public.deposit_wallets AS deposit
    JOIN public.deposit_wallet_accepted_assets AS accepted ON accepted.deposit_wallet_id = deposit.id
    JOIN public.chain_asset_symbols AS asked ON asked.chain_asset_id = accepted.chain_asset_id
    LEFT JOIN public.wallet_asset_balances AS balance
      ON balance.wallet_id = deposit.wallet_id AND balance.chain_asset_id = accepted.chain_asset_id
   WHERE deposit.id = $1::uuid
   ORDER BY asked.symbol, accepted.chain_asset_id
`;

// Money in an asset the address does not accept, waiting for the operator's decision.
export const ARRIVALS_SQL = `
  SELECT incident.chain_asset_id, asked.symbol, trim_scale(incident.amount)::text AS amount
    FROM public.unrequested_arrival_incidents AS incident
    JOIN public.chain_asset_symbols AS asked ON asked.chain_asset_id = incident.chain_asset_id
   WHERE incident.deposit_wallet_id = $1::uuid AND incident.status = 'open'
   ORDER BY asked.symbol, incident.chain_asset_id
`;

// Confirmed payments per UTC day of confirmation from $2 on: per asset, and per day alone (no asset) counting each
// transaction once. A reverted payment is not confirmed, so it counts nowhere.
export const RECEIVED_SQL = `
  SELECT paid.day::text AS day, paid.chain_asset_id, paid.symbol, trim_scale(sum(paid.amount))::text AS amount,
         count(DISTINCT paid.chain_transaction_id)::int AS deposits
    FROM (SELECT (payment.confirmed_at AT TIME ZONE 'UTC')::date AS day, payment.chain_asset_id, payment.symbol,
                 payment.amount, payment.chain_transaction_id
            FROM public.customer_payments AS payment
           WHERE payment.deposit_wallet_id = $1::uuid AND payment.state = 'confirmed'
             AND payment.confirmed_at >= $2::timestamptz) AS paid
   GROUP BY GROUPING SETS ((paid.day, paid.chain_asset_id, paid.symbol), (paid.day))
   ORDER BY paid.day, paid.symbol
`;

export const RANGES = [7, 30, 90] as const;

/** The UTC days of a range ending today, oldest first, as YYYY-MM-DD. */
export function rangeDays(days: number, now = new Date()): string[] {
  const today = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate());
  return Array.from({ length: days }, (_, k) => new Date(today - (days - 1 - k) * 86_400_000).toISOString().slice(0, 10));
}

type Received = { day: string; chain_asset_id: string | null; symbol: string | null; amount: string; deposits: number };

/** Each asset's amount per day and the deposits per day, every day of the range present, empty ones as zero. */
export function dailySeries(days: string[], rows: Received[]) {
  const at = new Map(days.map((day, k) => [day, k]));
  const deposits = days.map(() => 0);
  const assets = new Map<string, { chain_asset_id: string; symbol: string; amounts: string[] }>();
  for (const row of rows) {
    const k = at.get(row.day);
    if (k === undefined) continue;
    if (row.chain_asset_id === null) {
      deposits[k] = Number(row.deposits);
      continue;
    }
    const asset = assets.get(row.chain_asset_id)
      ?? { chain_asset_id: row.chain_asset_id, symbol: String(row.symbol ?? ""), amounts: days.map(() => "0") };
    asset.amounts[k] = row.amount;
    assets.set(row.chain_asset_id, asset);
  }
  return { days, deposits, received: [...assets.values()].sort((a, b) => a.symbol.localeCompare(b.symbol)) };
}

/** One customer address's assets now, its arrivals waiting for a decision, and its daily payments. */
export function initCustomerAssetsApi(app: express.Application, admin: AdminForth) {
  app.get(`${CONSOLE_API_BASE}/deposit-wallets/:id/assets`, admin.express.authorize(requireAction("deposit_wallets:show",
    async (req: IAdminUserExpressRequest, res: express.Response) => {
      res.setHeader("Cache-Control", "no-store");
      const request = req as unknown as express.Request;
      const id = String(request.params.id ?? "");
      const range = Number(request.query.days ?? 30);
      if (!isUuid(id) || !RANGES.includes(range as (typeof RANGES)[number])) {
        res.status(400).json({ error: "Not a customer address id, or not a range of 7, 30 or 90 days" });
        return;
      }
      try {
        const client = admin.resource("deposit_wallets").dataConnector.client;
        const accepts = await client.query(ACCEPTS_SQL, [id]);
        if (!accepts.rows[0]) {
          res.status(404).json({ error: "Customer not found" });
          return;
        }
        const days = rangeDays(range);
        const [assets, arrivals, received] = await Promise.all([
          client.query(ASSETS_SQL, [id]),
          sessionCan(req.adminUser, "chain_transactions:list") ? client.query(ARRIVALS_SQL, [id]) : { rows: [] },
          sessionCan(req.adminUser, "payments:list") ? client.query(RECEIVED_SQL, [id, `${days[0]}T00:00:00Z`]) : null,
        ]);
        res.json({
          all_assets: accepts.rows[0].all_assets === true, accepts: accepts.rows[0].symbols ?? [],
          assets: assets.rows, arrivals: arrivals.rows, series: received ? dailySeries(days, received.rows) : null,
        });
      } catch (error) {
        console.error(`customer assets query failed: ${error instanceof Error ? error.message : String(error)}`);
        res.status(503).json({ error: "The customer's assets are unavailable" });
      }
    })));
}
