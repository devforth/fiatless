-- Rule: a customer address's history job covers only an asset the address accepts: one it requested or, on an address
--   made for every asset, an active asset of its network that takes deposits or that the address received.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_history_backfill_job_asset.
-- Without it: a walk could cover an asset its address does not accept, or an address made for every asset could never
--   enroll its history.
CREATE TRIGGER history_backfill_job_assets_validate_accepted BEFORE INSERT ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.validate_new_history_backfill_job_asset();
COMMENT ON TRIGGER history_backfill_job_assets_validate_accepted ON public.history_backfill_job_assets IS
    'Rule: a customer address''s history job covers only an asset the address accepts: one it requested or, on an '
    'address made for every asset, an active asset of its network that takes deposits or that the address '
    'received. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_history_backfill_job_asset. Without it: a walk could cover an asset its address does not accept, '
    'or an address made for every asset could never enroll its history.';
