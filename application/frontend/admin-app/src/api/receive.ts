import express from "express";
import AdminForth from "adminforth";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import { isUuid } from "./fiatless.js";
import { exactCommand, isText } from "./command.js";
import { refused, route } from "./route.js";
import { CATALOG_ASSETS_SQL } from "./catalog.js";
import { CHECKPOINT_SQL } from "./overview.js";
import { runningAssets, type RunningAsset } from "./publicApi.js";
import { reasonOf } from "../logSafe.js";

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

export const RECEIVE_ADDRESS_SQL = `
  SELECT treasury.address
    FROM public.wallet_meta AS meta
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
   WHERE meta.blockchain_id = $1
`;

// The deposit toasts' read (balances.read): treasury top-ups in a block, and those confirmed in the last 30 minutes with
// whether their network counts them by itself. A transaction any wallet of ours pays into is our own (a sweep, a
// payout's change), not a top-up. No hash or sender, yet a sensitive field's key hides its column only: on a public
// chain an amount with its time leads to the address too, so a role that must not learn addresses gets no
// balances.read (operate/run/access.md#roles).
export const RECEIVE_ARRIVALS_SQL = `
  SELECT pending.id AS chain_transaction_id, pending.blockchain_id, chain.name AS chain_name, chain.network,
         movement.chain_asset_id, movement.symbol, movement.wallet_amount::text AS amount, pending.state, status.counted
    FROM public.wallet_meta AS meta
    JOIN public.blockchains AS chain ON chain.id = meta.blockchain_id
    JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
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
type CatalogAsset = {
  id: string;
  coin_id: string;
  network_id: string;
  symbol: string;
  name?: string;
  standard: string;
};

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
    return [
      {
        network_id: network.blockchain_id,
        name: network.name,
        network: network.network,
        chain_code: network.chain_code,
        explorer_url: network.explorer_url ?? null,
        scanner: scanner
          ? {
              last_successful_scan_at: scanner.last_successful_scan_at,
              scanner_lag: scanner.scanner_lag,
              scanner_stale: scanner.scanner_stale,
              halted_at: scanner.halted_at,
              failing: scanner.failing,
            }
          : null,
        assets: own.map((asset) => {
          const funding = status.get(`${network.blockchain_id}:${asset.id}`);
          return {
            asset_id: asset.id,
            coin_id: asset.coin_id,
            symbol: asset.symbol,
            name: typeof asset.name === "string" ? asset.name : "",
            standard: asset.standard,
            counted: funding?.counted ?? null,
            reason: funding?.reason ?? null,
          };
        }),
      },
    ];
  });
}

type Options = ReturnType<typeof receiveOptions>;

// A network named, or the one network a coin is on: several need an explicit choice, with no default.
function chosenNetwork(options: Options, coinId: string | undefined, networkId: string | undefined) {
  const carrying = options.filter(
    (network) =>
      (networkId === undefined || network.network_id === networkId) &&
      (coinId === undefined || network.assets.some((asset) => asset.coin_id === coinId)),
  );
  if (carrying.length === 0) return { found: false as const };
  return { found: true as const, network: networkId !== undefined || carrying.length === 1 ? carrying[0] : null };
}

const REVEAL_FIELDS = { coin_id: isText, network_id: isText };

export function initReceiveApi(app: express.Application, admin: AdminForth, mode: AdminRuntimeMode) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Row[];
  // DB and backend errors can name columns, roles and hosts: log the cause, show a state.
  const unavailable = (what: string, error: unknown) => {
    console.error(`receive ${what} failed: ${reasonOf(error)}`);
    return `The receive ${what} are unavailable`;
  };

  const readOptions = async () => {
    const [catalog, running, networks, statuses, checkpoints] = await Promise.all([
      query(CATALOG_ASSETS_SQL, [mode === "mainnet", null]),
      runningAssets(),
      query(RECEIVE_NETWORKS_SQL),
      query(RECEIVE_STATUS_SQL),
      query(CHECKPOINT_SQL),
    ]);
    return receiveOptions(activeAssets(catalog, running), networks, statuses, checkpoints);
  };

  // The list alone, whatever the query: a link or a chart makes the viewer's browser send a GET with no click.
  route(app, admin, {
    method: "get",
    path: "/receive/options",
    key: "custom:treasury.receive",
    handle: async ({ res }) => {
      try {
        res.json({ networks: await readOptions() });
      } catch (error: unknown) {
        res.status(503).json({ error: unavailable("options", error) });
      }
    },
  });

  // Each address shown is audited first; a row that cannot be written shows nothing.
  route(app, admin, {
    method: "post",
    path: "/receive/address",
    key: "custom:treasury.receive",
    parse: async (req) => {
      const command = exactCommand(req.body, REVEAL_FIELDS);
      if (!command.ok) return command;
      const { coin_id: coinId, network_id: networkId } = command.value as { coin_id?: string; network_id?: string };
      if (coinId === undefined && networkId === undefined) return refused("Name a coin_id, a network_id or both");
      if ([coinId, networkId].some((value) => value !== undefined && !isUuid(value))) {
        return refused("coin_id and network_id must be uuids");
      }
      let options: Options;
      try {
        options = await readOptions();
      } catch (error: unknown) {
        return refused(unavailable("options", error), 503);
      }
      const chosen = chosenNetwork(options, coinId, networkId);
      if (!chosen.found) return refused("No treasury here receives that", 404);
      if (chosen.network === null) return refused("That coin is on several networks: name its network_id");
      return { ok: true, value: { target: String(chosen.network.network_id), coinId: coinId ?? null } };
    },
    audit: ({ target, coinId }) => ({
      action: "treasury.receive",
      targetType: "blockchain",
      targetId: target,
      after: { coin_id: coinId },
    }),
    handle: async ({ res, value: { target } }) => {
      try {
        const [row] = await query(RECEIVE_ADDRESS_SQL, [target]);
        res.json({ address: row ? { network_id: target, address: row.address } : null });
      } catch (error: unknown) {
        res.status(503).json({ error: unavailable("options", error) });
      }
    },
  });

  route(app, admin, {
    method: "get",
    path: "/receive/arrivals",
    key: "custom:balances.read",
    handle: async ({ res }) => {
      try {
        const rows = await query(RECEIVE_ARRIVALS_SQL);
        res.json({
          arrivals: rows.map((row) => ({
            id: row.chain_transaction_id,
            asset_id: row.chain_asset_id,
            network_id: row.blockchain_id,
            chain_name: row.chain_name,
            network: row.network,
            symbol: row.symbol,
            amount: row.amount,
            stage: arrivalStage(row.state, row.counted),
          })),
        });
      } catch (error: unknown) {
        res.status(503).json({ error: unavailable("arrivals", error) });
      }
    },
  });
}
