BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 239 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Nothing read it: a coin never frees itself by time. Its two checks and its index go with the columns. The lifecycle
-- guard that read the token follows with the definitions; until then it refuses every change of a reservation.
ALTER TABLE public.bitcoin_utxo_reservations
    DROP COLUMN lease_owner,
    DROP COLUMN lease_acquired_at,
    DROP COLUMN lease_expires_at,
    DROP COLUMN lease_fencing_token;

COMMIT;
