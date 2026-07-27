BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 32 downgrade must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- The downgrade refuses while any Tron signed intent exists. These rows are the
-- only record of what was signed and until when it could be included; dropping
-- them would erase the evidence that decides whether an ambiguous send is dead
-- or still live.
LOCK TABLE public.tron_transaction_intents IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.tron_transaction_intents) THEN
        RAISE EXCEPTION 'refusing to drop Tron outbound signed intents while any exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER tron_transaction_intents_insert_guard
    ON public.tron_transaction_intents;
DROP FUNCTION public.validate_new_tron_transaction_intent();

DROP TRIGGER tron_transaction_intents_immutable
    ON public.tron_transaction_intents;
DROP FUNCTION public.reject_tron_transaction_intent_mutation();

DROP TABLE public.tron_transaction_intents;

COMMIT;
