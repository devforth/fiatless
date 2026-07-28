BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 67 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Restores migration 6's three-value destination_type. Re-admitting
-- `token_account` re-opens the SPL misroute described in the up migration: the
-- outbound loader still derives an associated token account from whatever
-- address it is given, so a destination supplied as an already-derived account
-- seeds a different one.

ALTER TABLE public.withdrawals
    DROP CONSTRAINT withdrawals_destination_type_check;
ALTER TABLE public.withdrawals
    ADD CONSTRAINT withdrawals_destination_type_check CHECK (
        destination_type IN ('address', 'wallet_owner', 'token_account')
    );

COMMENT ON COLUMN public.withdrawals.destination_type IS NULL;

COMMIT;
