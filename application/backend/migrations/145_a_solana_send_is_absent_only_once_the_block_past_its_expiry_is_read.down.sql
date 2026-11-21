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

-- Rollback: absence is proven again once the scanner reads the expiry's own block. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                            JOIN public.chain_blocks AS block
                              ON block.id = checkpoint.last_block_id
                             AND block.blockchain_id = checkpoint.blockchain_id
                             AND block.status = 'canonical'
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:solana:canonical:v1'
                             AND checkpoint.halted_at IS NULL
                             AND checkpoint.scanner_stale IS FALSE
                             AND checkpoint.last_error IS NULL
                             AND (block.metadata->>'block_height')::bigint >= intent.last_valid_block_height
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'solana'
           );
$$;

COMMIT;
