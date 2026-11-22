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

-- Rollback: the function as the catalog held it before this version, and the two grants. The lock and the evidence
-- guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.enforce_console_audit_namespace()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    -- Every other writer — the runtime, the CLI, a worker — is untouched. This
    -- constrains one identity, the one that gained INSERT below.
    IF current_user <> 'fiatless_admin' THEN
        RETURN NEW;
    END IF;

    IF NEW.actor_type <> 'admin_user' THEN
        RAISE EXCEPTION 'the console may only record admin_user actions, not %', NEW.actor_type
            USING ERRCODE = '42501';
    END IF;
    IF NEW.action !~ '^admin_console\.[a-z0-9_]+(\.[a-z0-9_]+)*$' THEN
        RAISE EXCEPTION 'the console may only record admin_console.* actions, not %', NEW.action
            USING ERRCODE = '42501';
    END IF;

    -- Read from the database, never from the admin container. The trail is
    -- ordered against rows written by other processes, and a skewed clock in
    -- one of them would interleave an incident's evidence wrongly.
    NEW.occurred_at := clock_timestamp();
    NEW.created_at := clock_timestamp();
    RETURN NEW;
END;
$function$;

GRANT UPDATE, DELETE ON public.audit_events TO fiatless_runtime;
GRANT SELECT ON public.wallet_sync_cursors TO fiatless_admin;

COMMIT;
