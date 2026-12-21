BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 212 rollback must run as fiatless_schema_owner, got %', current_user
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

-- A down runs no definitions: the triggers and functions that write wallet_activity go with it, or every movement
-- write would fail until a migrate applied the previous release's definitions. The next up applies them again.
DROP TRIGGER IF EXISTS wallet_movements_recount_wallet_activity ON public.wallet_movements;
DROP TRIGGER IF EXISTS wallet_movements_recount_changed_wallet_activity ON public.wallet_movements;
DROP TRIGGER IF EXISTS wallet_movements_recount_deleted_wallet_activity ON public.wallet_movements;
DROP TRIGGER IF EXISTS chain_transactions_recount_wallet_activity ON public.chain_transactions;
DROP FUNCTION IF EXISTS public.recount_wallet_activity_of_changed_movements();
DROP FUNCTION IF EXISTS public.recount_wallet_activity_of_reverted_transaction();
DROP FUNCTION IF EXISTS public.recount_wallet_activity(uuid[]);
-- Its guard trigger goes with it.
DROP TABLE public.wallet_activity;

COMMIT;
