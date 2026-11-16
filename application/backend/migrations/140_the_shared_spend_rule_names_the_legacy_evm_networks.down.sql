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

-- Rollback: the shared spend rule spells the legacy EVM networks itself again.
-- The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid, required_revision bigint)
    RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT CASE
        WHEN EXISTS (
                 SELECT 1
                   FROM public.blockchains AS blockchain
                   JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                  WHERE blockchain.id = checked_blockchain_id
                    AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$'))
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_runtime_identities AS runtime
                  WHERE runtime.blockchain_id = checked_blockchain_id)
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_sync_checkpoints AS typed_checkpoint
                  WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
                    AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$')
        THEN (
            SELECT count(*)
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        ) = 1 AND EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS checkpoint
             WHERE checkpoint.blockchain_id = checked_blockchain_id
               AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
               AND checkpoint.allowlist_revision >= required_revision
               AND checkpoint.version > 0
               AND checkpoint.next_position > 0
               AND checkpoint.last_block_id IS NOT NULL
               AND checkpoint.last_block_hash IS NOT NULL
               AND btrim(checkpoint.last_block_hash) <> ''
               AND checkpoint.node_heads_observed_at IS NOT NULL
               AND checkpoint.last_successful_scan_at IS NOT NULL
               AND checkpoint.scanner_stale IS FALSE
               AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id, checkpoint.scanner_lag)
               AND checkpoint.halted_at IS NULL
               AND checkpoint.halt_reason IS NULL
               AND checkpoint.last_error IS NULL)
        ELSE true
    END
$$;

DROP FUNCTION public.evm_network_predates_identities(uuid);

COMMIT;
