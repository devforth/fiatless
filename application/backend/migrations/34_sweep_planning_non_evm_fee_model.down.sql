BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 34 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Locks are taken session-first, matching migrations 27, 28, 30 and 33, so a
-- concurrent sweep transaction cannot deadlock against this one.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_balance_observations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_native_plans IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_erc20_balance_observations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_erc20_plans IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_erc20_plan_legs IN ACCESS EXCLUSIVE MODE;

-- The downgrade refuses rather than discards.
--
-- Every refusal below is an UNSCOPED EXISTS over the table. This is a
-- deliberate departure from the guards in migrations 18-27, which all read
-- `runtime.namespace = 'eip155'` and therefore become NO-OPS the moment a
-- second chain shares these tables — a rollback would report success while
-- dropping the constraints out from under live non-EVM rows. Do not copy that
-- pattern into anything new.
DO $$
DECLARE
    target RECORD;
    offending BIGINT;
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_native_plans WHERE fee_mode = 'tron_resource'
    ) OR EXISTS (
        SELECT 1 FROM public.evm_sweep_erc20_plan_legs WHERE fee_mode = 'tron_resource'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: non-EVM sweep fee plans exist'
            USING ERRCODE = '55000';
    END IF;

    -- A non-hex address anywhere means a non-EVM plan is on record. Restoring
    -- the 0x-only CHECK would fail validation anyway; refusing first gives the
    -- operator the real reason instead of a constraint-violation trace.
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_sessions', 'treasury_address'),
              ('evm_sweep_items', 'source_address'),
              ('evm_sweep_balance_observations', 'source_address'),
              ('evm_sweep_native_plans', 'source_address'),
              ('evm_sweep_native_plans', 'destination_address'),
              ('evm_sweep_erc20_balance_observations', 'source_address'),
              ('evm_sweep_erc20_balance_observations', 'token_contract_address'),
              ('evm_sweep_erc20_plans', 'source_address'),
              ('evm_sweep_erc20_plans', 'treasury_address'),
              ('evm_sweep_erc20_plans', 'token_contract_address'),
              ('evm_sweep_erc20_plan_legs', 'from_address'),
              ('evm_sweep_erc20_plan_legs', 'to_address')
          ) AS t(table_name, column_name)
    LOOP
        EXECUTE format(
            'SELECT count(*) FROM public.%I WHERE %I !~ ''^0x[0-9a-f]{40}$''',
            target.table_name, target.column_name) INTO offending;
        IF offending > 0 THEN
            RAISE EXCEPTION
                'refusing to downgrade: %.% holds % non-EVM address(es)',
                target.table_name, target.column_name, offending
                USING ERRCODE = '55000';
        END IF;
    END LOOP;

    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_balance_observations'),
              ('evm_sweep_native_plans'),
              ('evm_sweep_erc20_balance_observations'),
              ('evm_sweep_erc20_plans')
          ) AS t(table_name)
    LOOP
        EXECUTE format(
            'SELECT count(*) FROM public.%I WHERE eip155_chain_id IS NULL',
            target.table_name) INTO offending;
        IF offending > 0 THEN
            RAISE EXCEPTION
                'refusing to downgrade: % holds % row(s) with no EIP-155 chain id',
                target.table_name, offending
                USING ERRCODE = '55000';
        END IF;
    END LOOP;
END;
$$;

DROP TRIGGER evm_sweep_erc20_plans_chain_identity ON public.evm_sweep_erc20_plans;
DROP TRIGGER evm_sweep_erc20_balance_observations_chain_identity ON public.evm_sweep_erc20_balance_observations;
DROP TRIGGER evm_sweep_native_plans_chain_identity ON public.evm_sweep_native_plans;
DROP TRIGGER evm_sweep_balance_observations_chain_identity ON public.evm_sweep_balance_observations;
DROP FUNCTION public.assert_sweep_chain_identity_pairing();

ALTER TABLE public.evm_sweep_erc20_plans
    ALTER COLUMN eip155_chain_id SET NOT NULL;
ALTER TABLE public.evm_sweep_erc20_balance_observations
    ALTER COLUMN eip155_chain_id SET NOT NULL;
ALTER TABLE public.evm_sweep_native_plans
    ALTER COLUMN eip155_chain_id SET NOT NULL;
ALTER TABLE public.evm_sweep_balance_observations
    ALTER COLUMN eip155_chain_id SET NOT NULL;

-- Addresses back to EVM-only. The generated names the up migration replaced are
-- not restorable, so the restored constraints keep explicit names; the
-- expression is what matters, and it is byte-identical to migrations 18-22.
DO $$
DECLARE
    target RECORD;
BEGIN
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_sessions', 'treasury_address'),
              ('evm_sweep_items', 'source_address'),
              ('evm_sweep_balance_observations', 'source_address'),
              ('evm_sweep_native_plans', 'source_address'),
              ('evm_sweep_native_plans', 'destination_address'),
              ('evm_sweep_erc20_balance_observations', 'source_address'),
              ('evm_sweep_erc20_balance_observations', 'token_contract_address'),
              ('evm_sweep_erc20_plans', 'source_address'),
              ('evm_sweep_erc20_plans', 'treasury_address'),
              ('evm_sweep_erc20_plans', 'token_contract_address'),
              ('evm_sweep_erc20_plan_legs', 'from_address'),
              ('evm_sweep_erc20_plan_legs', 'to_address')
          ) AS t(table_name, column_name)
    LOOP
        EXECUTE format(
            'ALTER TABLE public.%I DROP CONSTRAINT %I',
            target.table_name,
            'ck_' || target.table_name || '_' || target.column_name || '_shape');
        EXECUTE format($evm$
            ALTER TABLE public.%I ADD CONSTRAINT %I CHECK (
                %I ~ '^0x[0-9a-f]{40}$' AND
                %I <> '0x0000000000000000000000000000000000000000'
            )$evm$,
            target.table_name,
            'ck_' || target.table_name || '_' || target.column_name || '_evm',
            target.column_name, target.column_name);
    END LOOP;
END;
$$;

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_anchor_evm CHECK (
        fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
        fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
    ),
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_gas_limit,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_gas_limit_evm CHECK (gas_limit > 0),
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_mode_evm CHECK (
        fee_mode IN ('legacy','eip1559')
    ),
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape,
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape CHECK (
        (
            fee_mode = 'legacy' AND fee_observed_base_fee_atomic = 0 AND
            legacy_gas_price_atomic > 0 AND max_priority_fee_atomic = 0 AND
            max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic = gas_limit * legacy_gas_price_atomic
        ) OR (
            fee_mode = 'eip1559' AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic > 0 AND
            max_fee_per_gas_atomic >= max_priority_fee_atomic AND
            maximum_fee_atomic = gas_limit * max_fee_per_gas_atomic
        )
    );

ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_quote_started_at CHECK (
        (fee_mode = 'none' AND fee_quote_started_at IS NULL) OR
        (fee_mode IN ('legacy','eip1559') AND
         fee_quote_started_at IS NOT NULL AND fee_quote_started_at <= planned_at)
    ),
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_mode,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_mode_evm CHECK (
        fee_mode IN ('none','legacy','eip1559')
    ),
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape,
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape CHECK (
        (
            fee_mode = 'none' AND fee_policy = 'none' AND fee_provider = '' AND
            fee_policy_digest = '' AND fee_observed_block_position = 0 AND
            fee_observed_block_hash = '' AND fee_observed_base_fee_atomic = 0 AND
            gas_limit = 0 AND
            legacy_gas_price_atomic = 0 AND max_priority_fee_atomic = 0 AND
            max_fee_per_gas_atomic = 0 AND maximum_fee_atomic = 0
        ) OR (
            fee_mode = 'legacy' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            fee_observed_base_fee_atomic = 0 AND
            gas_limit > 0 AND legacy_gas_price_atomic > 0 AND
            max_priority_fee_atomic = 0 AND max_fee_per_gas_atomic = 0 AND
            maximum_fee_atomic = gas_limit * legacy_gas_price_atomic
        ) OR (
            fee_mode = 'eip1559' AND fee_policy IN ('slow','normal','fast') AND
            fee_policy_digest ~ '^sha256:[0-9a-f]{64}$' AND
            fee_provider ~ '^[a-z0-9][a-z0-9._-]{0,99}$' AND
            fee_observed_block_hash ~ '^0x[0-9a-f]{64}$' AND
            fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000' AND
            gas_limit > 0 AND legacy_gas_price_atomic = 0 AND
            max_priority_fee_atomic > 0 AND
            max_fee_per_gas_atomic >= max_priority_fee_atomic AND
            maximum_fee_atomic = gas_limit * max_fee_per_gas_atomic
        )
    );

COMMIT;
