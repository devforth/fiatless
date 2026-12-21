BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 213 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Refuses while public holds anything but the seeded role, configuration and the runner's bookkeeping.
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
           AND c.relname NOT IN ('schema_migrations', 'schema_definitions')
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSIF relation IN ('payout_approval_settings', 'node_read_modes', 'withdrawal_refund_codes') THEN
            -- Configuration, not evidence.
            occupied := FALSE;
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

-- The definitions that name the table go with it, their triggers too; fiatless migrate applies their files again.
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_effects() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_events() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_transaction() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends_of_changed_wallets() CASCADE;
DROP FUNCTION IF EXISTS public.forget_pending_own_spends(uuid[]);
DROP VIEW IF EXISTS public.customer_payments;
DROP INDEX public.idx_chain_transactions_pending_sender;
DROP TABLE public.pending_own_spend_verdicts;

COMMIT;
