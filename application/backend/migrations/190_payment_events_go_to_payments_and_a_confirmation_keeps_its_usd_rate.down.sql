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

-- Rollback: the role CHECK, the payout trigger and its function as versions 2 and 149 left them. The evidence guard is
-- the previous head's.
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

ALTER TABLE public.project_chain_transaction_roles
    DROP CONSTRAINT project_chain_transaction_roles_role_check,
    ADD CONSTRAINT project_chain_transaction_roles_role_check CHECK (((role)::text = ANY (ARRAY[('deposit'::character varying)::text, ('withdrawal'::character varying)::text, ('sweep'::character varying)::text, ('manual'::character varying)::text])));

CREATE FUNCTION public.queue_late_work_of_payout()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM public.signed_transaction_intents AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.tx_hash
           OFFSET 0) AS landed
     WHERE intent.withdrawal_id = NEW.id AND landed.blockchain_id = intent.blockchain_id
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

CREATE TRIGGER withdrawals_queue_late_work
    AFTER UPDATE OF status ON public.withdrawals
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION public.queue_late_work_of_payout();

DROP TABLE public.transaction_usd_rates;

COMMIT;
