BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 40 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 40. The lock and the evidence guard are version 33's,
-- unchanged: the head's down is the first statement of any rollback.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

-- Version 37's views, verbatim.
CREATE OR REPLACE VIEW public.treasury_funding_networks AS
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

CREATE OR REPLACE VIEW public.treasury_funding_status AS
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

DROP TABLE public.treasury_counts;
DROP FUNCTION public.validate_treasury_count();
DROP TABLE public.treasury_custody;
DROP FUNCTION public.guard_treasury_custody_reading();

COMMIT;
