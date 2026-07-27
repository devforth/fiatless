BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 47 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Refuse the rollback if any consolidation was ever signed.
--
-- Same reasoning as migration 42's: bitcoin_sweep_intents is the record of which
-- coins have had a transaction signed over them, and a signed Bitcoin
-- transaction never expires. Dropping that record would let the reservation be
-- released and its coins re-spent by a withdrawal, while the consolidation bytes
-- remain valid and broadcastable by anyone holding them.
DO $$
DECLARE
    signed_count BIGINT;
BEGIN
    SELECT count(*) INTO signed_count FROM public.bitcoin_sweep_intents;
    IF signed_count > 0 THEN
        RAISE EXCEPTION
            'refusing to roll back migration 47: % Bitcoin sweep intents exist and their coins may still be spendable by transactions that were already signed',
            signed_count
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Restore migration 42's function exactly. Leaving the two-table version behind
-- would reference bitcoin_sweep_intents after this migration has dropped it, and
-- the guard would then fail closed on every release — turning a rollback into an
-- outage of the withdrawal lane.
CREATE OR REPLACE FUNCTION public.reject_release_of_signed_bitcoin_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    signed_intent UUID;
BEGIN
    IF NEW.status <> 'released' OR OLD.status = 'released' THEN
        RETURN NEW;
    END IF;
    SELECT intent.signed_transaction_intent_id INTO signed_intent
      FROM public.bitcoin_transaction_intents AS intent
     WHERE intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS bitcoin_sweep_transaction_links_immutable
    ON public.bitcoin_sweep_transaction_links;
DROP FUNCTION IF EXISTS public.reject_bitcoin_sweep_link_mutation();
DROP TABLE IF EXISTS public.bitcoin_sweep_transaction_links;

DROP TRIGGER IF EXISTS bitcoin_sweep_intents_validate ON public.bitcoin_sweep_intents;
DROP FUNCTION IF EXISTS public.validate_new_bitcoin_sweep_intent();
DROP TRIGGER IF EXISTS bitcoin_sweep_intents_immutable ON public.bitcoin_sweep_intents;
DROP FUNCTION IF EXISTS public.reject_bitcoin_sweep_intent_mutation();
DROP TABLE IF EXISTS public.bitcoin_sweep_intents;

DROP TRIGGER IF EXISTS bitcoin_sweep_runs_validate_reservation ON public.bitcoin_sweep_runs;
DROP FUNCTION IF EXISTS public.validate_bitcoin_sweep_run_reservation();
DROP TABLE IF EXISTS public.bitcoin_sweep_runs;

COMMIT;
