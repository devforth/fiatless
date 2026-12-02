import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { fieldKey, sessionCan } from "../permissions.js";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";
import { CUSTOMER_STATUS } from "../custom/walletListState.js";

// Mirrors customerStatus() in custom/walletListState.ts.
const STATUS_SQL = `CASE WHEN d.history_sync_status = 'failed' THEN 'failed'
  WHEN d.history_sync_status = 'completed' THEN 'ready' ELSE 'syncing' END`;

export const BALANCES_SQL = `SELECT wallet_id, chain_asset_id, asset_key, standard, decimals, coin_code, symbol, asset_name, logo_url,
              confirmed_amount::text AS confirmed_amount, pending_amount::text AS pending_amount,
              transaction_count::text AS transaction_count, last_activity_at, history_sync_status, history_complete
              FROM public.wallet_asset_balances WHERE wallet_id = ANY($1::uuid[]) ORDER BY (standard <> 'native'), symbol`;

/** Which list, what the viewer may see, and its order: everything that changes the statements' text. */
export type ListShape = { deposit: boolean; addressVisible: boolean; balancesVisible: boolean; sort: string; direction: "ASC" | "DESC" };

export function listOrders(deposit: boolean, addressVisible: boolean): Record<string, string> {
  return deposit
    ? { customer: "d.external_id", chain: "b.name", created: "d.created_at" }
    : { chain: "b.name", address: addressVisible ? "w.address" : "w.id", activity: "activity.last_activity_at" };
}

// Every value travels as a parameter; only the shape is text. api/wallets.sql.json holds each shape's statements, which
// the Go suite plans on a migrated schema as the console's role.
export function listStatements({ deposit, addressVisible, balancesVisible, sort, direction }: ListShape) {
  const joins = deposit
    ? "FROM public.deposit_wallets d JOIN public.blockchains b ON b.id = d.blockchain_id LEFT JOIN public.chains family ON family.id = b.chain_id"
    : "FROM public.wallets w JOIN public.wallet_meta m ON m.id = w.meta_id JOIN public.blockchains b ON b.id = m.blockchain_id LEFT JOIN public.chains family ON family.id = b.chain_id LEFT JOIN public.deposit_wallets d ON d.id = w.id AND d.wallet_id = w.id";
  const where = deposit
    ? `WHERE ($1::uuid IS NULL OR b.id = $1)
               AND ($2::text IS NULL OR d.external_id ILIKE $2 OR ($3::boolean AND d.address ILIKE $2))
               AND ($4::text IS NULL OR ${STATUS_SQL} = $4)`
    : `WHERE ($1::uuid IS NULL OR b.id = $1)
               AND ($2::text IS NULL OR ($3::boolean AND w.address ILIKE $2) OR ${balancesVisible ? `EXISTS (
                 SELECT 1 FROM public.wallet_asset_balances asset
                  WHERE asset.wallet_id = w.id AND (asset.symbol ILIKE $2 OR asset.asset_name ILIKE $2))` : "FALSE"})`;
  const activity = deposit ? "" : balancesVisible
    ? "LEFT JOIN (SELECT wallet_id, max(last_activity_at) AS last_activity_at FROM public.wallet_asset_balances GROUP BY wallet_id) activity ON activity.wallet_id = w.id"
    : "CROSS JOIN (SELECT NULL::timestamptz AS last_activity_at) activity";
  const projection = deposit
    ? `d.id, d.external_id, CASE WHEN $3::boolean THEN d.address END AS address,
               d.history_sync_status, d.history_sync_failure_code, d.history_sync_failure_message, d.created_at,
               d.accepts_all_assets, ARRAY(SELECT DISTINCT asked.symbol FROM public.deposit_wallet_accepted_assets accepted
                 JOIN public.chain_asset_symbols asked ON asked.chain_asset_id = accepted.chain_asset_id
                WHERE accepted.deposit_wallet_id = d.id ORDER BY 1) AS accepts`
    : `w.id, CASE WHEN $3::boolean THEN w.address END AS address, activity.last_activity_at,
               CASE WHEN d.id IS NOT NULL THEN d.history_sync_status WHEN w.address = m.main_wallet THEN m.history_sync_status END AS history_sync_status`;
  const values = deposit ? 4 : 3;
  return {
    count: `SELECT count(*)::int AS total, count(DISTINCT b.id)::int AS chain_count
              ${deposit ? ", count(DISTINCT d.external_id)::int AS customers" : ""}
              ${joins} ${where}`,
    chains: `SELECT DISTINCT b.id, b.name, b.network ${joins} ORDER BY b.name, b.network`,
    rows: `SELECT ${projection}, b.id AS blockchain_id, b.name AS chain_name, b.network, family.name AS family_name, family.logo_url
            ${joins} ${activity} ${where} ORDER BY ${sort} ${direction} NULLS LAST, ${deposit ? "d.id" : addressVisible ? "w.address, w.id" : "w.id"}
            LIMIT $${values + 1} OFFSET $${values + 2}`,
  };
}

/** Every statement the two lists can run, by shape: what api/wallets.sql.json must hold. */
export function listVariants(): Record<string, string> {
  const variants: Record<string, string> = { balances: BALANCES_SQL };
  for (const deposit of [false, true]) {
    for (const addressVisible of [false, true]) {
      for (const balancesVisible of deposit ? [false] : [false, true]) {
        for (const sort of new Set(Object.values(listOrders(deposit, addressVisible)))) {
          for (const direction of ["ASC", "DESC"] as const) {
            const shape = `${deposit ? "customers" : "wallets"} address=${addressVisible} balances=${balancesVisible}`;
            const statements = listStatements({ deposit, addressVisible, balancesVisible, sort, direction });
            variants[`${shape} count`] = statements.count;
            variants[`${shape} chains`] = statements.chains;
            variants[`${shape} rows by ${sort} ${direction}`] = statements.rows;
          }
        }
      }
    }
  }
  return variants;
}

/** Batch reads for the two wallet catalogues. Amounts stay decimal strings. */
export function initWalletsApi(app: express.Application, admin: AdminForth) {
  const handler = (deposit: boolean) => async (req: IAdminUserExpressRequest, res: express.Response) => {
    const resource = deposit ? "deposit_wallets" : "wallets";
        res.setHeader("Cache-Control", "no-store");
        const query = (req as unknown as express.Request).query;
        const addressVisible = sessionCan(req.adminUser, fieldKey(resource, "address"));
        const balancesVisible = !deposit && sessionCan(req.adminUser, "wallets:show");
        const search = typeof query.search === "string" ? query.search.trim().slice(0, 255) : "";
        const chain = typeof query.chain === "string" ? query.chain : "";
        if (chain && !isUuid(chain)) {
          res.status(400).json({ error: "Not a chain id" });
          return;
        }
        // Customers pages by ten, as the S lists do.
        const limit = [10, 25, 50, 100].includes(Number(query.limit)) ? Number(query.limit) : 25;
        const page = Math.max(1, Math.min(100000, Math.floor(Number(query.page) || 1)));
        const direction = query.direction === "asc" ? "ASC" : query.direction === "desc" || deposit ? "DESC" : "ASC";
        const orders = listOrders(deposit, addressVisible);
        const sort = Object.hasOwn(orders, String(query.sort)) ? orders[String(query.sort)] : deposit ? "d.created_at" : "b.name";
        const values: unknown[] = [chain || null, search ? `%${search.replace(/[\\%_]/g, "\\$&")}%` : null, addressVisible];
        if (deposit) values.push(Object.hasOwn(CUSTOMER_STATUS, String(query.status)) ? query.status : null);
        const statements = listStatements({ deposit, addressVisible, balancesVisible, sort, direction });
        try {
          const client = admin.resource(resource).dataConnector.client;
          const [count, chains] = await Promise.all([
            client.query(statements.count, values),
            client.query(statements.chains),
          ]);
          const total = Number(count.rows[0]?.total ?? 0);
          const currentPage = Math.min(page, Math.max(1, Math.ceil(total / limit)));
          const rows = await client.query(statements.rows, [...values, limit, (currentPage - 1) * limit]);
          if (balancesVisible && rows.rows.length) {
            const balances = await client.query(BALANCES_SQL, [rows.rows.map((row: { id: string }) => row.id)]);
            const byWallet = new Map<string, unknown[]>();
            for (const balance of balances.rows) {
              const assets = byWallet.get(balance.wallet_id) ?? [];
              assets.push(balance);
              byWallet.set(balance.wallet_id, assets);
            }
            for (const row of rows.rows) row.balances = byWallet.get(row.id) ?? [];
          }
          res.json({ rows: rows.rows, ...count.rows[0], page: currentPage, limit, chains: chains.rows, address_visible: addressVisible, balances_visible: balancesVisible });
        } catch (error) {
          console.error(`${resource} list query failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: `${deposit ? "Customers" : "Wallets"} are unavailable` });
        }
  };
  app.get(`${CONSOLE_API_BASE}/wallets/list`, admin.express.authorize(requireAction("wallets:list", handler(false))));
  app.get(`${CONSOLE_API_BASE}/deposit-wallets/list`, admin.express.authorize(requireAction("deposit_wallets:list", handler(true))));
}
