import express from "express";
import AdminForth from "adminforth";
import { fieldKey, sessionCan } from "../permissions.js";
import { isUuid } from "./fiatless.js";
import { refused, route, type ConsoleRequest, type Parsed } from "./route.js";
import { CUSTOMER_STATUS } from "../../custom/shared/walletListState.js";
import { reasonOf } from "../logSafe.js";

// The Wallets and Customers lists. Every value is a bound parameter; each statement is a constant, and a list's rows end
// with one of its fixed orders, picked by name. api/wallets.sql.json holds every statement, which the Go suite plans on a
// migrated schema as the console's role (internal/guards/console_sql_plans_test.go).

/** A page of a wallet's or a page's balances, by wallet: the Wallets list and a wallet's own page read the same. */
export const BALANCES_SQL = `SELECT wallet_id, chain_asset_id, asset_key, standard, decimals, coin_code, symbol, asset_name, logo_url,
  confirmed_amount::text AS confirmed_amount, pending_amount::text AS pending_amount, transaction_count::text AS transaction_count,
  last_activity_at, history_sync_status, history_complete
  FROM public.wallet_asset_balances WHERE wallet_id = ANY($1::uuid[]) ORDER BY (standard <> 'native'), confirmed_amount DESC, symbol`;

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

// $1 network or null, $2 an ILIKE pattern or null, $3 whether the viewer may read (and search) addresses. A viewer who
// may not read balances neither sees nor searches them: those statements never touch wallet_assets or wallet_activity.
const WALLETS_AFTER = `JOIN public.wallet_meta m ON m.id = w.meta_id JOIN public.blockchains b ON b.id = m.blockchain_id
  LEFT JOIN public.chains family ON family.id = b.chain_id LEFT JOIN public.deposit_wallets d ON d.id = w.id AND d.wallet_id = w.id`;
const WALLETS_JOINS = `FROM public.wallets w ${WALLETS_AFTER}`;
// The assets a search names, matched once in the asset list rather than per wallet.
const NAMED_ASSETS = `ARRAY(SELECT listed.chain_asset_id FROM public.chain_asset_deployments listed
      JOIN public.coins coin ON coin.id = listed.coin_id WHERE coin.symbol ILIKE $2 OR coin.name ILIKE $2)`;
const WALLETS_WHERE = {
  // A wallet's movements are looked up by its key; the few credited gaps are read once.
  withBalances: `WHERE ($1::uuid IS NULL OR b.id = $1) AND ($2::text IS NULL OR ($3::boolean AND w.address ILIKE $2)
    OR EXISTS (SELECT 1 FROM public.wallet_assets held WHERE NOT held.credited AND held.wallet_id = w.id
      AND held.chain_asset_id = ANY (${NAMED_ASSETS}))
    OR w.id IN (SELECT held.wallet_id FROM public.wallet_assets held WHERE held.credited
      AND held.chain_asset_id = ANY (${NAMED_ASSETS})))`,
  withoutBalances: `WHERE ($1::uuid IS NULL OR b.id = $1) AND ($2::text IS NULL OR ($3::boolean AND w.address ILIKE $2))`,
} as const;
const WALLETS_ACTIVITY = {
  withBalances: `LEFT JOIN public.wallet_activity activity ON activity.wallet_id = w.id`,
  withoutBalances: `CROSS JOIN (SELECT NULL::timestamptz AS last_activity_at) activity`,
} as const;
// A column list, not a statement: the Go plan test plans every static literal that starts with SELECT.
const WALLETS_COLUMNS = `w.id, CASE WHEN $3::boolean THEN w.address END AS address, activity.last_activity_at,
  CASE WHEN d.id IS NOT NULL THEN d.history_sync_status WHEN w.derivation_index = 0 THEN m.history_sync_status END AS history_sync_status,
  b.id AS blockchain_id, b.name AS chain_name, b.network, family.name AS family_name, family.logo_url`;
const WALLETS_COUNT = `SELECT count(*)::int AS total, count(DISTINCT b.id)::int AS chain_count ${WALLETS_JOINS}`;
const WALLETS_CHAINS = `SELECT DISTINCT b.id, b.name, b.network ${WALLETS_JOINS} ORDER BY b.name, b.network`;

type Balances = keyof typeof WALLETS_WHERE;

export const WALLETS_SQL = {
  withBalances: { count: `${WALLETS_COUNT} ${WALLETS_WHERE.withBalances}`, chains: WALLETS_CHAINS },
  withoutBalances: { count: `${WALLETS_COUNT} ${WALLETS_WHERE.withoutBalances}`, chains: WALLETS_CHAINS },
} as const;

// A page's ids first, by the filter and the order alone, then their columns, in the same order: joining every
// wallet's columns before the page is cut read them all. Every wallet has its meta and network, so their left joins
// keep every row, and PostgreSQL drops each that neither reads, as it does the dates for the other orders.
const walletsPage = (balances: Balances, order: string) =>
  `SELECT ${WALLETS_COLUMNS} FROM (SELECT w.id FROM public.wallets w LEFT JOIN public.wallet_meta m ON m.id = w.meta_id
      LEFT JOIN public.blockchains b ON b.id = m.blockchain_id ${WALLETS_ACTIVITY[balances]}
      ${WALLETS_WHERE[balances]} ORDER BY ${order} LIMIT $4 OFFSET $5) page
    JOIN public.wallets w ON w.id = page.id ${WALLETS_AFTER} ${WALLETS_ACTIVITY[balances]} ORDER BY ${order}`;

// Each list's orders by the name the page asks for; the last key breaks ties so a page never repeats a row.
export const CUSTOMER_ORDERS = {
  customer: { ASC: "d.external_id ASC NULLS LAST, d.id", DESC: "d.external_id DESC NULLS LAST, d.id" },
  chain: { ASC: "b.name ASC NULLS LAST, d.id", DESC: "b.name DESC NULLS LAST, d.id" },
  created: { ASC: "d.created_at ASC NULLS LAST, d.id", DESC: "d.created_at DESC NULLS LAST, d.id" },
} as const;

// An address the viewer may not read is no order either: it sorts by id instead.
export const WALLET_ORDERS = {
  shown: {
    chain: { ASC: "b.name ASC NULLS LAST, w.address, w.id", DESC: "b.name DESC NULLS LAST, w.address, w.id" },
    address: { ASC: "w.address ASC NULLS LAST, w.address, w.id", DESC: "w.address DESC NULLS LAST, w.address, w.id" },
    activity: {
      ASC: "activity.last_activity_at ASC NULLS LAST, w.address, w.id",
      DESC: "activity.last_activity_at DESC NULLS LAST, w.address, w.id",
    },
  },
  hidden: {
    chain: { ASC: "b.name ASC NULLS LAST, w.id", DESC: "b.name DESC NULLS LAST, w.id" },
    address: { ASC: "w.id ASC NULLS LAST, w.id", DESC: "w.id DESC NULLS LAST, w.id" },
    activity: {
      ASC: "activity.last_activity_at ASC NULLS LAST, w.id",
      DESC: "activity.last_activity_at DESC NULLS LAST, w.id",
    },
  },
} as const;

type Direction = "ASC" | "DESC";
type Order = { readonly ASC: string; readonly DESC: string };

// The only text a request adds to a statement: one of the orders above, then the page's two parameters.
const paged = (rows: string, order: string, values: number) =>
  `${rows} ORDER BY ${order} LIMIT $${values + 1} OFFSET $${values + 2}`;

/** What both lists read from the query; a chain that is not a uuid is refused. */
type ListQuery = {
  chain: string | null;
  pattern: string | null;
  limit: number;
  page: number;
  sort: string;
  direction: Direction | null;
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
      direction: query.direction === "asc" ? "ASC" : query.direction === "desc" ? "DESC" : null,
    },
  };
}

type Client = { query(sql: string, values?: unknown[]): Promise<{ rows: Record<string, any>[] }> };

/** One page of a list: its count, the chains it spans, and the rows of the page asked for (or its last). */
async function listPage(
  client: Client,
  sql: { count: string; chains: string },
  rowsSql: string,
  values: unknown[],
  asked: ListQuery,
) {
  const [count, chains] = await Promise.all([client.query(sql.count, values), client.query(sql.chains)]);
  const total = Number(count.rows[0]?.total ?? 0);
  const page = Math.min(asked.page, Math.max(1, Math.ceil(total / asked.limit)));
  const rows = await client.query(rowsSql, [...values, asked.limit, (page - 1) * asked.limit]);
  return { rows: rows.rows, ...count.rows[0], page, limit: asked.limit, chains: chains.rows };
}

const orderOf = (orders: Record<string, Order>, sort: string, fallback: string, direction: Direction) =>
  (Object.hasOwn(orders, sort) ? orders[sort] : orders[fallback])[direction];

function unavailable(res: express.Response, what: string, error: unknown): void {
  console.error(`${what} list query failed: ${reasonOf(error)}`);
  res.status(503).json({ error: `${what} are unavailable` });
}

/** Every statement the two lists can run, by name: what api/wallets.sql.json must hold. */
export function listVariants(): Record<string, string> {
  const variants: Record<string, string> = { balances: BALANCES_SQL };
  const add = (
    shape: string,
    sql: { count: string; chains: string },
    orders: Record<string, Order>,
    rows: (order: string) => string,
  ) => {
    variants[`${shape} count`] = sql.count;
    variants[`${shape} chains`] = sql.chains;
    for (const [name, order] of Object.entries(orders)) {
      for (const direction of ["ASC", "DESC"] as const)
        variants[`${shape} rows by ${name} ${direction}`] = rows(order[direction]);
    }
  };
  add("customers", CUSTOMERS_SQL, CUSTOMER_ORDERS, (order) => paged(CUSTOMERS_SQL.rows, order, 4));
  for (const [shape, balances] of [
    ["balances", "withBalances"],
    ["no balances", "withoutBalances"],
  ] as const) {
    for (const address of ["shown", "hidden"] as const)
      add(`wallets ${shape} address ${address}`, WALLETS_SQL[balances], WALLET_ORDERS[address], (order) =>
        walletsPage(balances, order),
      );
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
      const order = orderOf(CUSTOMER_ORDERS, value.sort, "created", value.direction ?? "DESC");
      try {
        const client = admin.resource("deposit_wallets").dataConnector.client as Client;
        const page = await listPage(
          client,
          CUSTOMERS_SQL,
          paged(CUSTOMERS_SQL.rows, order, 4),
          [value.chain, value.pattern, addressVisible, status],
          value,
        );
        res.json({ ...page, address_visible: addressVisible, balances_visible: false });
      } catch (error) {
        unavailable(res, "Customers", error);
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/wallets/list",
    key: "wallets:list",
    parse: listQuery,
    handle: async ({ req, res, value }) => {
      const addressVisible = sessionCan(req.adminUser, fieldKey("wallets", "address"));
      const balancesVisible = sessionCan(req.adminUser, "wallets:show");
      const order = orderOf(
        WALLET_ORDERS[addressVisible ? "shown" : "hidden"],
        value.sort,
        "chain",
        value.direction ?? "ASC",
      );
      try {
        const client = admin.resource("wallets").dataConnector.client as Client;
        const variant = balancesVisible ? "withBalances" : "withoutBalances";
        const page = await listPage(
          client,
          WALLETS_SQL[variant],
          walletsPage(variant, order),
          [value.chain, value.pattern, addressVisible],
          value,
        );
        if (balancesVisible && page.rows.length) {
          const balances = await client.query(BALANCES_SQL, [page.rows.map((row) => row.id)]);
          const byWallet = Map.groupBy(balances.rows, (balance) => balance.wallet_id);
          for (const row of page.rows) row.balances = byWallet.get(row.id) ?? [];
        }
        res.json({ ...page, address_visible: addressVisible, balances_visible: balancesVisible });
      } catch (error) {
        unavailable(res, "Wallets", error);
      }
    },
  });
}
