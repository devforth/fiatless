import type { IAdminForth } from "adminforth";
import { reasonOf } from "../logSafe.js";

// Each row's own USD rate, kept as its transaction confirmed (or within a day after): never today's price.
export const USD_RATES_SQL = `
  SELECT rate.chain_transaction_id::text AS chain_transaction_id, rate.chain_asset_id::text AS chain_asset_id,
         rate.usd_rate::text AS usd_rate
    FROM unnest($1::uuid[], $2::uuid[]) AS asked (chain_transaction_id, chain_asset_id)
    JOIN public.transaction_usd_rates AS rate
      ON rate.chain_transaction_id = asked.chain_transaction_id AND rate.chain_asset_id = asked.chain_asset_id`;

const id = (value: unknown) => (typeof value === "string" && value !== "" ? value : null);

/** Sets _usd_rate on each row: its rate, or null when it has none (its USD shows unknown, never zero). */
export async function annotateUsdRates(rows: Record<string, unknown>[], adminforth: IAdminForth, resourceId: string) {
  for (const row of rows) row._usd_rate = null;
  const asked = rows.filter((row) => id(row.chain_transaction_id) && id(row.chain_asset_id));
  if (asked.length === 0) return;
  try {
    const { rows: rates } = await adminforth
      .resource(resourceId)
      .dataConnector.client.query(USD_RATES_SQL, [
        asked.map((row) => row.chain_transaction_id),
        asked.map((row) => row.chain_asset_id),
      ]);
    const byKey = new Map<string, string>(
      rates.map((rate: Record<string, string>) => [
        `${rate.chain_transaction_id}:${rate.chain_asset_id}`,
        rate.usd_rate,
      ]),
    );
    for (const row of asked) row._usd_rate = byKey.get(`${row.chain_transaction_id}:${row.chain_asset_id}`) ?? null;
  } catch (error: unknown) {
    // The amounts still show; each USD reads unknown.
    console.error(`USD rate read failed: ${reasonOf(error)}`);
  }
}
