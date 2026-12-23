import express from "express";
import AdminForth from "adminforth";
import { fieldKey, sessionCan } from "../permissions.js";
import { isUuid } from "./fiatless.js";
import { refused, route, type ConsoleRequest, type Parsed } from "./route.js";
import { CUSTOMER_STATUS } from "../../custom/shared/walletListState.js";
import { reasonOf } from "../logSafe.js";

// The Customers list. Every value is a bound parameter; each statement is a constant, and the rows end with one of its
// fixed orders, picked by name. api/wallets.sql.json holds every statement, which the Go suite plans on a migrated
// schema as the console's role (internal/guards/console_sql_plans_test.go).

// $1 network or null, $2 an ILIKE pattern or null, $3 whether the viewer may read (and search) addresses, $4 a status
// (the CASE mirrors customerStatus() in custom/shared/walletListState.ts).
const CUSTOMERS_FROM = `FROM public.deposit_wallets d JOIN public.blockchains b ON b.id = d.blockchain_id
  LEFT JOIN public.chains family ON family.id = b.chain_id
  WHERE ($1::uuid IS NULL OR b.id = $1) AND ($2::text IS NULL OR d.external_id ILIKE $2 OR ($3::boolean AND d.address ILIKE $2))
    AND ($4::text IS NULL OR CASE WHEN d.history_sync_status = 'failed' THEN 'failed'
      WHEN d.history_sync_status = 'completed' THEN 'ready' ELSE 'syncing' END = $4)`;

export const CUSTOMERS_SQL = {
  count: `SELECT count(*)::int AS total, count(DISTINCT b.id)::int AS chain_count, count(DISTINCT d.external_id)::int AS customers
    ${CUSTOMERS_FROM}`,
  chains: `SELECT DISTINCT b.id, b.name, b.network FROM public.deposit_wallets d JOIN public.blockchains b ON b.id = d.blockchain_id
    ORDER BY b.name, b.network`,
  rows: `SELECT d.id, d.external_id, CASE WHEN $3::boolean THEN d.address END AS address, d.history_sync_status,
    d.history_sync_failure_code, d.history_sync_failure_message, d.created_at, d.accepts_all_assets,
    ARRAY(SELECT DISTINCT asked.symbol FROM public.deposit_wallet_accepted_assets accepted
      JOIN public.chain_asset_symbols asked ON asked.chain_asset_id = accepted.chain_asset_id
      WHERE accepted.deposit_wallet_id = d.id ORDER BY 1) AS accepts,
    b.id AS blockchain_id, b.name AS chain_name, b.network, family.name AS family_name, family.logo_url
    ${CUSTOMERS_FROM}`,
} as const;

// The orders by the name the page asks for; the last key breaks ties so a page never repeats a row.
export const CUSTOMER_ORDERS = {
  customer: { ASC: "d.external_id ASC NULLS LAST, d.id", DESC: "d.external_id DESC NULLS LAST, d.id" },
  chain: { ASC: "b.name ASC NULLS LAST, d.id", DESC: "b.name DESC NULLS LAST, d.id" },
  created: { ASC: "d.created_at ASC NULLS LAST, d.id", DESC: "d.created_at DESC NULLS LAST, d.id" },
} as const;

// The only text a request adds to a statement: one of the orders above, then the page's two parameters.
const pageBy = (order: string) => `${CUSTOMERS_SQL.rows} ORDER BY ${order} LIMIT $5 OFFSET $6`;

/** What the list reads from the query; a chain that is not a uuid is refused. */
type ListQuery = {
  chain: string | null;
  pattern: string | null;
  limit: number;
  page: number;
  sort: string;
  direction: "ASC" | "DESC";
};

function listQuery(req: ConsoleRequest): Parsed<ListQuery> {
  const query = req.query;
  const chain = typeof query.chain === "string" ? query.chain : "";
  if (chain && !isUuid(chain)) return refused("Not a chain id");
  const search = typeof query.search === "string" ? query.search.trim().slice(0, 255) : "";
  return {
    ok: true,
    value: {
      chain: chain || null,
      pattern: search ? `%${search.replace(/[\\%_]/g, "\\$&")}%` : null,
      // Customers pages by ten, as the S lists do.
      limit: [10, 25, 50, 100].includes(Number(query.limit)) ? Number(query.limit) : 25,
      page: Math.max(1, Math.min(100000, Math.floor(Number(query.page) || 1))),
      sort: String(query.sort),
      direction: query.direction === "asc" ? "ASC" : "DESC",
    },
  };
}

type Client = { query(sql: string, values?: unknown[]): Promise<{ rows: Record<string, any>[] }> };

/** Every statement the list can run, by name: what api/wallets.sql.json must hold. */
export function listVariants(): Record<string, string> {
  const variants: Record<string, string> = {
    "customers count": CUSTOMERS_SQL.count,
    "customers chains": CUSTOMERS_SQL.chains,
  };
  for (const [name, order] of Object.entries(CUSTOMER_ORDERS)) {
    for (const direction of ["ASC", "DESC"] as const)
      variants[`customers rows by ${name} ${direction}`] = pageBy(order[direction]);
  }
  return variants;
}

export function initWalletsApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/deposit-wallets/list",
    key: "deposit_wallets:list",
    parse: listQuery,
    handle: async ({ req, res, value }) => {
      const addressVisible = sessionCan(req.adminUser, fieldKey("deposit_wallets", "address"));
      const status = Object.hasOwn(CUSTOMER_STATUS, String(req.query.status)) ? req.query.status : null;
      const orders = Object.hasOwn(CUSTOMER_ORDERS, value.sort)
        ? CUSTOMER_ORDERS[value.sort as keyof typeof CUSTOMER_ORDERS]
        : CUSTOMER_ORDERS.created;
      const values = [value.chain, value.pattern, addressVisible, status];
      try {
        const client = admin.resource("deposit_wallets").dataConnector.client as Client;
        const [count, chains] = await Promise.all([
          client.query(CUSTOMERS_SQL.count, values),
          client.query(CUSTOMERS_SQL.chains),
        ]);
        const total = Number(count.rows[0]?.total ?? 0);
        // The page asked for, or the last.
        const page = Math.min(value.page, Math.max(1, Math.ceil(total / value.limit)));
        const rows = await client.query(pageBy(orders[value.direction]), [
          ...values,
          value.limit,
          (page - 1) * value.limit,
        ]);
        res.json({
          rows: rows.rows,
          ...count.rows[0],
          page,
          limit: value.limit,
          chains: chains.rows,
          address_visible: addressVisible,
        });
      } catch (error) {
        console.error(`Customers list query failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Customers are unavailable" });
      }
    },
  });
}
