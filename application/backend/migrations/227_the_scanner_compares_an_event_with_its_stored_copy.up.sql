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

-- Locked first, in the order a running api's block write takes them, which would otherwise deadlock with the drops.
LOCK TABLE public.blockchains, public.chain_events, public.chain_event_observations, public.chain_ingest_conflicts
    IN ACCESS EXCLUSIVE MODE;

-- The scanner compares a block's answer with the stored event, transaction and effects, so the second copy of each
-- event and the record of two that differed go, their rows with them: nothing reads either.
DROP FUNCTION IF EXISTS public.protect_chain_event_observation_identity() CASCADE;
DROP TABLE public.chain_event_observations;
DROP TABLE public.chain_ingest_conflicts;

ALTER TABLE public.chain_events ADD COLUMN rewound_from jsonb;
COMMENT ON COLUMN public.chain_events.rewound_from IS
    'The blocks a reorg took this event from, by hash, each with the fee and outcome it gave the transaction. A block that comes back must give the same answer, or the network halts.';

COMMIT;
