BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 219 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The payouts that make a destination known, its tag included: an exchange's one address is paid under many tags. A
-- payout without a tag is -1, below every tag, so one equality finds either (payout_destination_known).
DROP INDEX public.idx_withdrawals_known_destinations;
CREATE INDEX idx_withdrawals_known_destinations
    ON public.withdrawals (blockchain_id, destination_address, COALESCE(destination_tag, -1))
    WHERE kind = 'payout' AND (approved_by IS NOT NULL OR status = 'confirmed');

COMMIT;
