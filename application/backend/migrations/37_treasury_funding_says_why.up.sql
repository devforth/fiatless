BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 37 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 37 -- treasury funding says why. The confirmation worker and the console read one
-- definition of the treasuries that may post, and one status per network and asset: counted
-- since when, or why not. A catch-up refused for its size is recorded, so it is not recounted
-- on every idle pass.

-- A family whose history certifies the treasury (EVM's cannot), a segwit or taproot Bitcoin
-- treasury (a legacy spend's txid can be altered in flight), the payout signer bound to the same
-- address, and the treasury's index-0 wallets row.
CREATE VIEW public.treasury_funding_networks AS
SELECT meta.blockchain_id, meta.id AS meta_id, meta.main_wallet AS address,
       meta.history_sync_status, treasury.id AS wallet_id, runtime.namespace
  FROM public.wallet_meta AS meta
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.wallets AS treasury
    ON treasury.meta_id = meta.id AND treasury.address = meta.main_wallet AND treasury."index" = 0
 WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana')
        OR (runtime.namespace = 'bip122' AND meta.main_wallet ~ '^(bc|tb|bcrt)1[qp]'))
   AND NOT EXISTS (
       SELECT 1 FROM public.chain_signer_bindings AS binding
        WHERE binding.blockchain_id = meta.blockchain_id
          AND binding.main_address <> meta.main_wallet);

-- An asset whose catch-up was larger than one transaction may post. Its backlog only grows while
-- the gate is shut, so the worker counts it again only once refused_at is an hour old.
CREATE TABLE public.treasury_funding_refusals (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    refused_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_funding_refusals_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_funding_refusals_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id)
);

ALTER TABLE public.treasury_funding_refusals OWNER TO fiatless_schema_owner;

-- reason is NULL when counted. A gate opens only from 'catching_up' or 'over_the_cap', and an
-- open gate stays counted whatever the treasury's walk does next: the gate is the asset's
-- coverage certificate, and history_sync_status only decides whether a new one may open.
-- An XRPL walk proves [floor, boundary] only, and a configured floor may postdate the account:
-- its history reaches the account's first transaction only when the node's balance reading
-- equals the sum of the walked effects, since an account holds XRP from the ledger it is created.
CREATE VIEW public.treasury_funding_status AS
SELECT meta.blockchain_id, asset.id AS chain_asset_id,
       (network.wallet_id IS NOT NULL AND gate.opened_at IS NOT NULL) AS counted,
       CASE WHEN network.wallet_id IS NOT NULL THEN gate.opened_at END AS counted_since,
       CASE
           WHEN network.wallet_id IS NULL THEN 'family_off'
           WHEN gate.opened_at IS NOT NULL THEN NULL
           WHEN network.history_sync_status <> 'completed' OR NOT EXISTS (
               SELECT 1
                 FROM public.history_backfill_jobs AS walk
                 JOIN public.history_backfill_job_assets AS snapshot
                   ON snapshot.history_backfill_job_id = walk.id
                WHERE walk.wallet_id = network.wallet_id AND walk.deposit_wallet_id IS NULL
                  AND walk.job_protocol = 1 AND walk.status = 'completed'
                  AND snapshot.chain_asset_id = asset.id) THEN 'history_incomplete'
           WHEN network.namespace = 'xrpl' AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_account_reserves AS reading
                 JOIN public.chain_assets AS xrp
                   ON xrp.blockchain_id = reading.blockchain_id AND xrp.standard = 'native'
                WHERE reading.blockchain_id = network.blockchain_id
                  AND reading.account_address = network.address
                  AND reading.xrp_balance_drops = (
                      SELECT COALESCE(sum(effect.amount), 0) * power(10::numeric, xrp.decimals)
                        FROM public.chain_effects AS effect
                        JOIN public.chain_events AS event
                          ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                       WHERE effect.chain_asset_id = xrp.id
                         AND effect.address = reading.account_address
                         AND effect.kind IN ('balance_delta', 'fee')
                         AND event.status = 'canonical'
                         AND event.finality IN ('confirmed', 'finalized')
                         AND event.block_position <= reading.observed_ledger)) THEN 'history_unproven'
           WHEN refusal.refused_at IS NOT NULL THEN 'over_the_cap'
           ELSE 'catching_up'
       END AS reason
  FROM public.wallet_meta AS meta
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
  LEFT JOIN public.treasury_funding_networks AS network ON network.meta_id = meta.id
  LEFT JOIN public.treasury_funding_gates AS gate
    ON gate.blockchain_id = asset.blockchain_id AND gate.chain_asset_id = asset.id
  LEFT JOIN public.treasury_funding_refusals AS refusal
    ON refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id;

GRANT SELECT ON public.treasury_funding_networks, public.treasury_funding_status TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON public.treasury_funding_refusals TO fiatless_runtime;
GRANT SELECT ON public.treasury_funding_gates, public.treasury_funding_status TO fiatless_admin;

COMMIT;
