BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 41 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback of version 41. The lock and the evidence guard are version 33's,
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

-- Version 40's function and constraint, verbatim.
CREATE OR REPLACE FUNCTION public.validate_treasury_count() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'treasury counts are evidence and never change'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.treasury_counts AS earlier
         WHERE earlier.blockchain_id = NEW.blockchain_id
           AND earlier.chain_asset_id = NEW.chain_asset_id
           AND earlier.position >= NEW.position) THEN
        RAISE EXCEPTION 'a treasury count at position % is not above the pin', NEW.position
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.posting_id
           AND posting.blockchain_id = NEW.blockchain_id
           AND posting.chain_asset_id = NEW.chain_asset_id
           AND posting.source_type = 'operator_adjustment'
           AND posting.direction = 'credit'
           AND posting.amount = NEW.gap
           AND posting.audit_event_id = NEW.audit_event_id) THEN
        RAISE EXCEPTION 'a treasury count must be the adjustment that credits its gap'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER TABLE public.treasury_counts
    DROP CONSTRAINT ck_treasury_counts_amounts,
    ADD CONSTRAINT ck_treasury_counts_amounts CHECK (
        treasury_custody >= 0 AND treasury_custody::text NOT IN ('NaN', 'Infinity')
        AND counted::text NOT IN ('NaN', 'Infinity', '-Infinity')
        AND gap > 0 AND gap = treasury_custody - counted),
    ALTER COLUMN posting_id SET NOT NULL,
    ALTER COLUMN audit_event_id SET NOT NULL;

ALTER TABLE public.treasury_custody
    DROP CONSTRAINT ck_treasury_custody_staked,
    DROP COLUMN staked_balance;

COMMIT;
