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

-- Rollback: only a segwit or taproot Bitcoin treasury posts again, as the catalog held the view before this version (its
-- namespace list as written, since the printed ARRAY form parses to another tree). The lock and the evidence guard are
-- the previous head's.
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

CREATE OR REPLACE VIEW public.treasury_funding_networks AS
 SELECT meta.blockchain_id,
    meta.id AS meta_id,
        CASE
            WHEN runtime.namespace::text = 'eip155'::text THEN lower(meta.main_wallet::text)::character varying
            ELSE meta.main_wallet
        END::character varying(255) AS address,
    meta.history_sync_status,
    treasury.id AS wallet_id,
    runtime.namespace
   FROM wallet_meta meta
     JOIN chain_runtime_identities runtime ON runtime.blockchain_id = meta.blockchain_id
     JOIN wallets treasury ON treasury.meta_id = meta.id AND treasury.address::text = meta.main_wallet::text AND treasury.index = 0
  WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana', 'eip155') OR runtime.namespace::text = 'bip122'::text AND meta.main_wallet::text ~ '^(bc|tb|bcrt)1[qp]'::text) AND NOT (EXISTS ( SELECT 1
           FROM chain_signer_bindings binding
          WHERE binding.blockchain_id = meta.blockchain_id AND
                CASE
                    WHEN runtime.namespace::text = 'eip155'::text THEN lower(binding.main_address::text) <> lower(meta.main_wallet::text)
                    ELSE binding.main_address::text <> meta.main_wallet::text
                END));

COMMIT;
