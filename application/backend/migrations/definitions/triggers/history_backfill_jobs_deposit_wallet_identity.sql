-- Rule: a history job names an active deposit wallet, or the network's main wallet, and keeps it.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running
--   validate_history_backfill_deposit_wallet_identity.
-- Without it: a history walk could credit the wrong deposit wallet's history.
CREATE TRIGGER history_backfill_jobs_deposit_wallet_identity BEFORE INSERT OR UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_deposit_wallet_identity();
COMMENT ON TRIGGER history_backfill_jobs_deposit_wallet_identity ON public.history_backfill_jobs IS
    'Rule: a history job names an active deposit wallet, or the network''s main wallet, and keeps it. Mechanism: '
    're-check only: BEFORE INSERT or UPDATE row trigger running validate_history_backfill_deposit_wallet_identity. '
    'Without it: a history walk could credit the wrong deposit wallet''s history.';
