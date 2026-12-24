BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 227 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The scanner compares a block's answer with the stored event, transaction and effects, so the second copy of each
-- event and the record of two that differed go, their rows with them: nothing reads either.
DROP FUNCTION IF EXISTS public.protect_chain_event_observation_identity() CASCADE;
DROP TABLE public.chain_event_observations;
DROP TABLE public.chain_ingest_conflicts;

COMMIT;
