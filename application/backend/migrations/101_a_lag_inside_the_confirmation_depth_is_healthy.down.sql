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

-- Rollback: the reservation trigger needs lag 0 again under a share lock. The lock and the evidence guard are the
-- previous head's.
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

CREATE OR REPLACE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
DECLARE
    chain_code VARCHAR(100);
    required_revision BIGINT;
    canonical_network BOOLEAN;
    canonical_streams INTEGER;
    checkpoint_id UUID;
BEGIN
    SELECT chain.code, withdrawal.allowlist_revision
      INTO chain_code, required_revision
      FROM public.withdrawals AS withdrawal
      JOIN public.blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    -- An immutable runtime identity is the durable proof that a network is
    -- served by a canonical runtime. The two legacy EVM tests are retained so a
    -- network provisioned before runtime identities existed stays gated, and the
    -- checkpoint test keeps a network gated even if its identity row were ever
    -- absent.
    canonical_network :=
        chain_code IN ('ethereum', 'bsc') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        EXISTS (
            SELECT 1
              FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = NEW.blockchain_id
        ) OR
        EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        );

    IF canonical_network THEN
        -- Exactly one canonical live lane per network. Zero means the runtime
        -- has not provisioned; more than one means two lanes disagree about the
        -- same chain, and neither may admit a spend.
        SELECT count(*)
          INTO canonical_streams
          FROM public.chain_sync_checkpoints AS typed_checkpoint
         WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
           AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$';
        IF canonical_streams <> 1 THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;

        SELECT checkpoint.id
          INTO checkpoint_id
          FROM public.chain_sync_checkpoints AS checkpoint
         WHERE checkpoint.blockchain_id = NEW.blockchain_id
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
           AND checkpoint.scanner_lag = 0
           AND checkpoint.halted_at IS NULL
           AND checkpoint.halt_reason IS NULL
           AND checkpoint.last_error IS NULL
         FOR SHARE;
        IF NOT FOUND OR checkpoint_id IS NULL THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    RETURN NEW;
END;
$_$;

COMMENT ON FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() IS 'Fail-closed money admission for every canonical chain. Missing, ambiguous, lagging, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints reject new reservations. Clearing halted_at alone never reopens spending.';

DROP FUNCTION public.scanner_lag_within_confirmations(uuid, bigint);

COMMIT;
