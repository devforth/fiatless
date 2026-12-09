-- Rule: a customer address's history job covers only an asset the address accepts: one it requested or, on an address
--   made for every asset, an active asset of its network that takes deposits or that the address received.
-- Mechanism: re-check only, before the insert: requested assets never change, and an asset turned off as a job is
--   written only widens what that job reads.
-- Without it: a walk could cover an asset its address does not accept, or an address made for every asset could never
--   enroll its history.
CREATE OR REPLACE FUNCTION public.validate_new_history_backfill_job_asset() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- The main wallet's job has no address of a customer: it covers the network's whole manifest.
    IF NEW.deposit_wallet_id IS NOT NULL AND NOT EXISTS (
        SELECT 1
          FROM public.deposit_wallet_accepted_assets AS accepted
         WHERE accepted.deposit_wallet_id = NEW.deposit_wallet_id
           AND accepted.chain_asset_id = NEW.chain_asset_id
           AND accepted.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'history job % would cover asset %, which deposit wallet % does not accept',
            NEW.history_backfill_job_id, NEW.chain_asset_id, NEW.deposit_wallet_id
            USING ERRCODE = '23503', CONSTRAINT = 'history_job_asset_accepted_by_its_address';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_history_backfill_job_asset() IS
    'Rule: a customer address''s history job covers only an asset the address accepts: one it requested or, on an '
    'address made for every asset, an active asset of its network that takes deposits or that the address '
    'received. Mechanism: re-check only, before the insert: requested assets never change, and an asset turned off '
    'as a job is written only widens what that job reads. Without it: a walk could cover an asset its address does '
    'not accept, or an address made for every asset could never enroll its history.';

REVOKE ALL ON FUNCTION public.validate_new_history_backfill_job_asset() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_history_backfill_job_asset() TO fiatless_runtime;

-- Rule: a customer address's history job covers only an asset the address accepts: one it requested or, on an address
--   made for every asset, an active asset of its network that takes deposits or that the address received.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_history_backfill_job_asset.
-- Without it: a walk could cover an asset its address does not accept, or an address made for every asset could never
--   enroll its history.
CREATE OR REPLACE TRIGGER history_backfill_job_assets_validate_accepted BEFORE INSERT ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.validate_new_history_backfill_job_asset();
COMMENT ON TRIGGER history_backfill_job_assets_validate_accepted ON public.history_backfill_job_assets IS
    'Rule: a customer address''s history job covers only an asset the address accepts: one it requested or, on an '
    'address made for every asset, an active asset of its network that takes deposits or that the address '
    'received. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_history_backfill_job_asset. Without it: a walk could cover an asset its address does not accept, '
    'or an address made for every asset could never enroll its history.';
