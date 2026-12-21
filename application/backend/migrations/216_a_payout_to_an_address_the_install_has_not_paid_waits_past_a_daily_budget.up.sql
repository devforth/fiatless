BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 216 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Under Auto, the payouts to addresses the install has not paid share one budget over 24 hours, so payouts small enough
-- to pass the other limits cannot warm an address up. An address becomes known once a person approved a payout to it,
-- or once its first confirmed payout is the given days old.
ALTER TABLE public.payout_approval_settings
    ADD COLUMN new_destinations_24h_usd numeric NOT NULL DEFAULT 1000,
    ADD COLUMN known_after_days integer NOT NULL DEFAULT 3,
    ADD CONSTRAINT ck_payout_approval_settings_new_destinations CHECK (
        new_destinations_24h_usd > (0)::numeric
        AND new_destinations_24h_usd < '1000000000000000'::numeric
        AND known_after_days BETWEEN 1 AND 365
    );
ALTER TABLE public.payout_approval_settings
    ALTER COLUMN new_destinations_24h_usd DROP DEFAULT,
    ALTER COLUMN known_after_days DROP DEFAULT;

-- Stamped by the approval guard as the payout is written; a payout from before this column has none and counts in no
-- new address's budget.
ALTER TABLE public.withdrawals
    ADD COLUMN new_destination boolean,
    ADD CONSTRAINT ck_withdrawals_new_destination CHECK (new_destination IS NULL OR kind = 'payout');
COMMENT ON COLUMN public.withdrawals.new_destination IS
    'Whether the payout''s destination was new to the install when the payout was written: no person had approved a '
    'payout to it, and no payout to it had confirmed the known_after_days before. Set at the insert, never changed.';

-- The payouts that make an address known: by idx_withdrawals_known_destinations, an address's alone.
CREATE INDEX idx_withdrawals_known_destinations ON public.withdrawals (blockchain_id, destination_address)
    WHERE kind = 'payout' AND (approved_by IS NOT NULL OR status = 'confirmed');

COMMIT;
