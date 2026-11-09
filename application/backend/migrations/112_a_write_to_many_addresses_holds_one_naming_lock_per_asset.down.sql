BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: version 105's key and 110's naming. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) RETURNS bigint
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT hashtextextended('fiatless:unrequested_arrival_naming:' || deposit_wallet_id::text || ':'
                            || chain_asset_id::text, 0)
$$;

CREATE OR REPLACE FUNCTION public.name_requested_effect_at_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    effects uuid[];
    deposits uuid[];
    wallets uuid[];
    assets uuid[];
    named uuid[];
    owners uuid[];
BEGIN
    -- As the writer's resolveWallet matches: one wallet per address on a network (uq_wallet_meta_blockchain).
    SELECT array_agg(holder.effect_id), array_agg(holder.deposit_wallet_id), array_agg(holder.wallet_id),
           array_agg(holder.chain_asset_id)
      INTO effects, deposits, wallets, assets
      FROM (SELECT effect.id AS effect_id, deposit.id AS deposit_wallet_id, deposit.wallet_id, effect.chain_asset_id
              FROM inserted AS effect
              JOIN public.wallet_meta AS meta ON meta.blockchain_id = effect.blockchain_id
              JOIN public.wallets AS wallet ON wallet.meta_id = meta.id AND wallet.address = effect.address
              JOIN public.deposit_wallets AS deposit
                ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
             WHERE effect.wallet_id IS NULL AND deposit.status = 'active' AND deposit.address = effect.address
               AND NOT EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                                WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
            UNION ALL
            SELECT effect.id, deposit.id, deposit.wallet_id, effect.chain_asset_id
              FROM inserted AS effect
              JOIN public.wallet_meta AS meta ON meta.blockchain_id = effect.blockchain_id
              JOIN public.wallets AS wallet
                ON wallet.meta_id = meta.id AND lower(btrim(wallet.address)) = effect.address
              JOIN public.deposit_wallets AS deposit
                ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
             WHERE effect.wallet_id IS NULL AND deposit.status = 'active'
               AND lower(btrim(deposit.address)) = effect.address
               AND EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                            WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
           ) AS holder;
    IF effects IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(naming.key)
       FROM (SELECT DISTINCT public.unrequested_arrival_naming_key(held.deposit_wallet_id, held.chain_asset_id) AS key
               FROM unnest(deposits, assets) AS held(deposit_wallet_id, chain_asset_id)
              ORDER BY 1) AS naming;
    -- Read after the locks, so a decision requesting the asset there has committed.
    SELECT array_agg(held.effect_id), array_agg(held.wallet_id) INTO named, owners
      FROM unnest(effects, deposits, wallets, assets) AS held(effect_id, deposit_wallet_id, wallet_id, chain_asset_id)
     WHERE EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = held.deposit_wallet_id
                      AND requested.chain_asset_id = held.chain_asset_id);
    IF named IS NULL THEN
        RETURN NULL;
    END IF;
    WITH renamed AS (
        UPDATE public.chain_effects AS effect SET wallet_id = owner.wallet_id
          FROM unnest(named, owners) AS owner(effect_id, wallet_id)
         WHERE effect.id = ANY (named) AND effect.id = owner.effect_id AND effect.wallet_id IS NULL
        RETURNING effect.event_id
    )
    -- As the writer does for an owned effect: without it the credit is never posted.
    INSERT INTO public.project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id, 'deposit'
      FROM renamed JOIN public.chain_events AS event ON event.id = renamed.event_id
     WHERE event.chain_transaction_id IS NOT NULL
    ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    RETURN NULL;
END;
$$;

COMMIT;
