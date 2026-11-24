import express from "express";
import AdminForth from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { CONSOLE_API_BASE, isUuid, onMainnet, requireAction } from "./fiatless.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { CHECKPOINT_SQL } from "./overview.js";
import { runningAssets, type RunningAsset } from "./publicApi.js";

// Topping up the treasury: where to send, and what is arriving there. Every route is no-store.

// Each network with a treasury; its address is read apart, once the reveal is audited.
export const RECEIVE_NETWORKS_SQL = `
  SELECT meta.blockchain_id, chain.name, chain.network, chain.explorer_url, family.code AS chain_code
    FROM public.wallet_meta AS meta
    JOIN public.blockchains AS chain ON chain.id = meta.blockchain_id
    JOIN public.chains AS family ON family.id = chain.chain_id
   ORDER BY chain.name, chain.network, meta.blockchain_id
`;

// Whether a top-up counts by itself, or why not (the same rule the treasury overview reads).
export const RECEIVE_STATUS_SQL = `
  SELECT blockchain_id, chain_asset_id, counted, reason FROM public.treasury_funding_status
`;

export const RECEIVE_ADDRESS_SQL = `SELECT main_wallet AS address FROM public.wallet_meta WHERE blockchain_id = $1`;

// The deposit toasts' read (balances.read): treasury top-ups in a block, and those confirmed in the last 30 minutes with
// whether their network counts them by itself. A transaction any wallet of ours pays into is our own (a sweep, a
// payout's change), not a top-up. No hash or sender: either leads to the address, which only an audited reveal shows.
export const RECEIVE_ARRIVALS_SQL = `
  SELECT pending.id AS chain_transaction_id, pending.blockchain_id, chain.name AS chain_name, chain.network,
         movement.chain_asset_id, movement.symbol, movement.wallet_amount::text AS amount, pending.state, status.counted
    FROM public.wallet_meta AS meta
    JOIN public.blockchains AS chain ON chain.id = meta.blockchain_id
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.address = meta.main_wallet
    JOIN public.chain_transactions AS pending
      ON pending.blockchain_id = meta.blockchain_id
     AND (pending.state IN ('detected', 'confirming')
          OR (pending.state = 'confirmed' AND pending.confirmed_at > now() - interval '30 minutes'))
    JOIN public.wallet_transactions AS movement
      ON movement.chain_transaction_id = pending.id AND movement.wallet_id = treasury.id
    LEFT JOIN public.treasury_funding_status AS status
      ON status.blockchain_id = meta.blockchain_id AND status.chain_asset_id = movement.chain_asset_id
   WHERE movement.wallet_amount > 0
     AND NOT EXISTS (
         SELECT 1 FROM public.wallet_transactions AS own
          WHERE own.chain_transaction_id = pending.id AND own.wallet_amount < 0)
   ORDER BY pending.id, movement.chain_asset_id
   LIMIT 100
`;

/** In a block; confirmed and counted by itself; confirmed where a person counts it; confirmed, counting unknown. */
export type ArrivalStage = "seen" | "credited" | "needs_count" | "confirmed";

export function arrivalStage(state: unknown, counted: unknown): ArrivalStage {
  if (state !== "confirmed") return "seen";
  return counted === true ? "credited" : counted === false ? "needs_count" : "confirmed";
}

type Row = Record<string, unknown>;
type CatalogAsset = { id: string; coin_id: string; network_id: string; symbol: string; name?: string; standard: string };

// Each active asset from the console's catalog, kept only where the backend runs it: a network not running here
// would show an address nobody scans.
export function activeAssets(catalog: Row[], running: RunningAsset[]): CatalogAsset[] {
  const live = new Set(running.map((asset) => asset.id));
  return catalog.filter((asset) => asset.state === "active" && live.has(String(asset.id))) as CatalogAsset[];
}

// Networks with a treasury and an active asset, their assets, and each one's scanner and funding state.
function receiveOptions(assets: CatalogAsset[], networks: Row[], statuses: Row[], checkpoints: Row[]) {
  const status = new Map(statuses.map((row) => [`${row.blockchain_id}:${row.chain_asset_id}`, row]));
  return networks.flatMap((network) => {
    const own = assets.filter((asset) => asset.network_id === network.blockchain_id);
    if (own.length === 0) return [];
    const scanner = checkpoints.find((row) => row.blockchain_id === network.blockchain_id);
    return [{
      network_id: network.blockchain_id,
      name: network.name,
      network: network.network,
      chain_code: network.chain_code,
      explorer_url: network.explorer_url ?? null,
      scanner: scanner ? {
        last_successful_scan_at: scanner.last_successful_scan_at, scanner_lag: scanner.scanner_lag,
        scanner_stale: scanner.scanner_stale, halted_at: scanner.halted_at, failing: scanner.failing,
      } : null,
      assets: own.map((asset) => {
        const funding = status.get(`${network.blockchain_id}:${asset.id}`);
        return {
          asset_id: asset.id, coin_id: asset.coin_id, symbol: asset.symbol, name: typeof asset.name === "string" ? asset.name : "",
          standard: asset.standard,
          counted: funding?.counted ?? null, reason: funding?.reason ?? null,
        };
      }),
    }];
  });
}

type Options = ReturnType<typeof receiveOptions>;

// A network named, or the one network a coin is on: several need an explicit choice, with no default.
function chosenNetwork(options: Options, coinId: string | undefined, networkId: string | undefined) {
  const carrying = options.filter((network) =>
    (networkId === undefined || network.network_id === networkId) &&
    (coinId === undefined || network.assets.some((asset) => asset.coin_id === coinId)));
  if (carrying.length === 0) return { found: false as const };
  return { found: true as const, network: networkId !== undefined || carrying.length === 1 ? carrying[0] : null };
}

export function initReceiveApi(app: express.Application, admin: AdminForth) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Row[];
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  // DB and backend errors can name columns, roles and hosts: log the cause, show a state.
  const unavailable = (res: express.Response, what: string, error: unknown) => {
    console.error(`receive ${what} failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: `The receive ${what} are unavailable` });
  };

  app.get(
    `${CONSOLE_API_BASE}/receive/options`,
    admin.express.authorize(
      requireAction("custom:treasury.receive", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        const { coin_id: coinId, network_id: networkId } = ((req as unknown as express.Request).query ?? {}) as Row;
        for (const value of [coinId, networkId]) {
          if (value !== undefined && !isUuid(value)) {
            res.status(400).json({ error: "coin_id and network_id must be uuids" });
            return;
          }
        }
        let options: Options;
        try {
          const [catalog, running, networks, statuses, checkpoints] = await Promise.all([
            query(CATALOG_ASSETS_SQL, [onMainnet(), null]), runningAssets(), query(RECEIVE_NETWORKS_SQL),
            query(RECEIVE_STATUS_SQL), query(CHECKPOINT_SQL),
          ]);
          options = receiveOptions(activeAssets(catalog, running), networks, statuses, checkpoints);
        } catch (error: unknown) {
          unavailable(res, "options", error);
          return;
        }
        if (coinId === undefined && networkId === undefined) {
          res.json({ networks: options, address: null });
          return;
        }
        const chosen = chosenNetwork(options, coinId as string | undefined, networkId as string | undefined);
        if (!chosen.found) {
          res.status(404).json({ error: "No treasury here receives that" });
          return;
        }
        if (chosen.network === null) {
          res.json({ networks: options, address: null });
          return;
        }
        const target = String(chosen.network.network_id);
        // Each address shown is audited first; a row that cannot be written shows nothing.
        const recorded = await guardWithAudit(auditEvents(), {
          adminUser: req.adminUser as never,
          action: "treasury.receive",
          targetType: "blockchain",
          targetId: target,
          after: { coin_id: coinId ?? null },
        });
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        try {
          const [row] = await query(RECEIVE_ADDRESS_SQL, [target]);
          res.json({ networks: options, address: row ? { network_id: target, address: row.address } : null });
        } catch (error: unknown) {
          unavailable(res, "options", error);
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/receive/arrivals`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const rows = await query(RECEIVE_ARRIVALS_SQL);
          res.json({
            arrivals: rows.map((row) => ({
              id: row.chain_transaction_id, asset_id: row.chain_asset_id, network_id: row.blockchain_id,
              chain_name: row.chain_name, network: row.network, symbol: row.symbol, amount: row.amount,
              stage: arrivalStage(row.state, row.counted),
            })),
          });
        } catch (error: unknown) {
          unavailable(res, "arrivals", error);
        }
      }),
    ),
  );
}
