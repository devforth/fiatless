BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 37 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Only the lock function changes, so nothing is rewritten and no refusal guard
-- is needed: narrowing the validation cannot orphan a row, and a Tron address
-- reaching the narrowed function fails loudly at lock time rather than silently.

-- The lane lock back to migration 25's body, verbatim. The advisory-lock key is
-- unchanged between the two versions by design, so a downgrade mid-flight does
-- not split the mutex -- only the validation narrows.
CREATE OR REPLACE FUNCTION public.acquire_evm_address_lane_lock(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF checked_blockchain_id IS NULL OR checked_address IS NULL OR
       checked_address <> lower(checked_address) OR
       checked_address !~ '^0x[0-9a-f]{40}$' OR
       checked_address = '0x0000000000000000000000000000000000000000' THEN
        RAISE EXCEPTION 'invalid EVM outbound address lane identity'
            USING ERRCODE = '23514';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended(
        'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address,
        0
    ));
END;
$$;

COMMIT;
