import express from "express";
import AdminForth from "adminforth";
import { RATE_PROVIDERS } from "../custom/rateSources.js";
import { CONSOLE_API_BASE, onMainnet, requireAction } from "./fiatless.js";

// The Assets and Prices pages read the registry and the rate tables themselves (migration 162), never the merchant API.

export const COINS_SQL = `SELECT id, code, name, symbol FROM public.coins ORDER BY symbol, code`;

// Each asset on this mode's networks; sweeping counts only while the network's auto sweep is on. Not chains.is_active:
// composition raises it, so it would hide what was provisioned without composing (a test, the review harness). An asset
// sweeps on its enabled policy row; Bitcoin's native, which keeps its minimum in its own setting, while it is active.
export const DEPLOYMENTS_SQL = `
  SELECT deployment.chain_asset_id AS id, deployment.coin_id, deployment.blockchain_id AS network_id,
         network.name AS network_name, network.network, family.code AS chain_code,
         deployment.standard, deployment.decimals, deployment.identity, deployment.state,
         deployment.deposit_enabled AS deposit, deployment.withdraw_enabled AS withdraw,
         (deployment.sweep_enabled OR (family.code = 'bitcoin' AND deployment.standard = 'native'
                                        AND deployment.state = 'active')) AND NOT EXISTS (
           SELECT 1 FROM public.chain_sweep_switches AS switch
            WHERE switch.blockchain_id = deployment.blockchain_id AND NOT switch.enabled) AS sweep
    FROM public.chain_asset_deployments AS deployment
    JOIN public.blockchains AS network ON network.id = deployment.blockchain_id
    JOIN public.chains AS family ON family.id = network.chain_id
   WHERE (network.network = 'EVM' OR (network.network IS NOT DISTINCT FROM 'MAINNET') = $1)
   ORDER BY network.name, deployment.chain_asset_id
`;

// The backend's own pairs (rates.Store.SourceStates) and the observation it would count for each: the mapped
// instrument only, and none for an instrument two coins share. Prices are text, never a float.
export const RATE_SOURCES_SQL = `
  SELECT coin.code AS coin_code, mapping.key AS provider, mapping.value #>> '{}' AS instrument,
         COALESCE(state.enabled, true) AS enabled, state.reason,
         state.observed_price::text AS observed_price, state.peer_median::text AS peer_median, state.peer_count,
         state.deviation_bps, state.recovering_since, state.changed_at, state.changed_by,
         observation.price::text AS price, observation.source_updated_at, observation.received_at
    FROM public.coins AS coin
    JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(coin.meta->'rate_sources') = 'object'
                                 THEN coin.meta->'rate_sources' ELSE '{}'::jsonb END) AS mapping ON true
    LEFT JOIN public.market_rate_source_states AS state ON state.coin_id = coin.id AND state.provider = mapping.key
    LEFT JOIN public.market_rate_observations AS observation
      ON observation.coin_id = coin.id AND observation.provider = mapping.key
     AND observation.instrument = mapping.value #>> '{}'
     AND NOT EXISTS (
         SELECT 1 FROM public.coins AS duplicate
          WHERE duplicate.id <> coin.id
            AND jsonb_typeof(duplicate.meta->'rate_sources'->mapping.key) = 'string'
            AND duplicate.meta->'rate_sources'->>mapping.key = mapping.value #>> '{}')
   WHERE jsonb_typeof(mapping.value) = 'string' AND btrim(mapping.value #>> '{}') <> ''
     AND mapping.key = ANY($1::text[])
   ORDER BY coin.code, mapping.key
`;

// The console's catalog of this mode's networks ($1: mainnet): names, family codes and the active confirmation rule.
// A console-added EVM network ('EVM') is always this mode's, here and in the two asset reads.
export const CATALOG_NETWORKS_SQL = `
  SELECT network.id, network.name, network.network, family.code AS chain_code, network.explorer_url,
         head.policy_version AS rule_version, policy.required_confirmation_count
    FROM public.blockchains AS network
    JOIN public.chains AS family ON family.id = network.chain_id
    LEFT JOIN public.confirmation_policy_heads AS head ON head.blockchain_id = network.id
    LEFT JOIN public.confirmation_policies AS policy
      ON policy.id = head.policy_id AND policy.version = head.policy_version AND policy.blockchain_id = network.id
   WHERE (network.network = 'EVM' OR (network.network IS NOT DISTINCT FROM 'MAINNET') = $1)
   ORDER BY network.name, network.id
`;

// Each asset of this mode's networks ($1), or of one network ($2), with its coin; the flags are what a person enabled.
export const CATALOG_ASSETS_SQL = `
  SELECT deployment.chain_asset_id AS id, deployment.blockchain_id AS network_id, deployment.coin_id,
         coin.code AS coin_code, coin.symbol, coin.name, coin.logo_url, deployment.standard, deployment.decimals,
         deployment.state, deployment.deposit_enabled AS deposit, deployment.withdraw_enabled AS withdraw
    FROM public.chain_asset_deployments AS deployment
    JOIN public.coins AS coin ON coin.id = deployment.coin_id
    JOIN public.blockchains AS network ON network.id = deployment.blockchain_id
   WHERE (network.network = 'EVM' OR (network.network IS NOT DISTINCT FROM 'MAINNET') = $1)
     AND ($2::uuid IS NULL OR deployment.blockchain_id = $2::uuid)
   ORDER BY network.name, coin.symbol, deployment.chain_asset_id
`;

type Row = Record<string, unknown>;

/** A network as the console's catalog names it. */
export function catalogNetworkOf(row: Row) {
  return {
    id: row.id, name: row.name, network: row.network, chain_code: row.chain_code, explorer_url: row.explorer_url ?? null,
    confirmation: row.rule_version == null ? null : {
      version: Number(row.rule_version),
      required_confirmation_count: row.required_confirmation_count == null ? null : Number(row.required_confirmation_count),
    },
  };
}

// A running collector keeps each provider's next poll ahead of now; five minutes past it, nothing is collecting.
export const RATE_PROVIDERS_SQL = `
  SELECT provider, next_poll_at, next_poll_at > now() - interval '5 minutes' AS polling
    FROM public.market_rate_provider_polls
   ORDER BY provider
`;

export function initCatalogApi(app: express.Application, admin: AdminForth) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("coins").dataConnector.client.query(sql, params)).rows as Record<string, unknown>[];
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (res: express.Response, label: string, error: unknown) => {
    console.error(`${label} query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: `${label} are unavailable` });
  };

  app.get(
    `${CONSOLE_API_BASE}/deployments`,
    admin.express.authorize(
      requireAction("coins:list", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const [coins, deployments] = await Promise.all([query(COINS_SQL), query(DEPLOYMENTS_SQL, [onMainnet()])]);
          res.json({ coins, deployments });
        } catch (error: unknown) {
          unavailable(res, "Assets", error);
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/catalog`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const [networks, assets] = await Promise.all([
            query(CATALOG_NETWORKS_SQL, [onMainnet()]), query(CATALOG_ASSETS_SQL, [onMainnet(), null]),
          ]);
          res.json({ networks: networks.map(catalogNetworkOf), assets });
        } catch (error: unknown) {
          unavailable(res, "Networks and assets", error);
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/rates/sources`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const [coins, sources, providers] = await Promise.all([
            query(COINS_SQL),
            query(RATE_SOURCES_SQL, [RATE_PROVIDERS.map((provider) => provider.name)]),
            query(RATE_PROVIDERS_SQL),
          ]);
          res.json({
            coins: coins.map(({ code, name, symbol }) => ({ code, name, symbol })),
            sources,
            providers: providers.map(({ provider, next_poll_at }) => ({ provider, next_poll_at })),
            collecting: providers.some((row) => row.polling === true),
          });
        } catch (error: unknown) {
          unavailable(res, "Price sources", error);
        }
      }),
    ),
  );
}
