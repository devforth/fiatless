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

-- Rollback: version 105's naming, once per inserted effect. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.name_requested_effect_at_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    folded boolean;
    holder record;
BEGIN
    SELECT runtime.namespace = 'eip155' INTO folded
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    -- As the writer's resolveWallet matches: one wallet per address on a network (uq_wallet_meta_blockchain).
    SELECT deposit.id, deposit.wallet_id INTO holder
      FROM public.wallets AS wallet
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
      JOIN public.deposit_wallets AS deposit
        ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
     WHERE NOT COALESCE(folded, false) AND meta.blockchain_id = NEW.blockchain_id
       AND deposit.status = 'active' AND wallet.address = NEW.address AND deposit.address = NEW.address
    UNION ALL
    SELECT deposit.id, deposit.wallet_id
      FROM public.wallets AS wallet
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
      JOIN public.deposit_wallets AS deposit
        ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
     WHERE COALESCE(folded, false) AND meta.blockchain_id = NEW.blockchain_id AND deposit.status = 'active'
       AND lower(btrim(wallet.address)) = NEW.address AND lower(btrim(deposit.address)) = NEW.address;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(public.unrequested_arrival_naming_key(holder.id, NEW.chain_asset_id));
    IF EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                WHERE requested.deposit_wallet_id = holder.id AND requested.blockchain_id = NEW.blockchain_id
                  AND requested.chain_asset_id = NEW.chain_asset_id) THEN
        NEW.wallet_id := holder.wallet_id;
        -- As the writer does for an owned effect: without it the credit is never posted.
        INSERT INTO public.project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
        SELECT event.chain_transaction_id, event.blockchain_id, 'deposit'
          FROM public.chain_events AS event
         WHERE event.id = NEW.event_id AND event.chain_transaction_id IS NOT NULL
        ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER chain_effects_name_requested_wallet BEFORE INSERT ON public.chain_effects
    FOR EACH ROW WHEN (NEW.wallet_id IS NULL) EXECUTE FUNCTION public.name_requested_effect_at_insert();

COMMIT;
