-- Rule: a history job names an active deposit wallet, or the network's main wallet, and keeps it.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a history walk could credit the wrong deposit wallet's history.
CREATE OR REPLACE FUNCTION public.validate_history_backfill_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id THEN
        RAISE EXCEPTION 'history job deposit ownership is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.deposit_wallet_id IS NULL THEN
        IF NOT EXISTS (
            SELECT 1
            FROM public.wallets w
            JOIN public.wallet_meta meta ON meta.id = w.meta_id
            WHERE w.id = NEW.wallet_id
              AND meta.blockchain_id = NEW.blockchain_id
              AND w.derivation_index = 0
        ) THEN
            RAISE EXCEPTION 'history job without a deposit wallet must be the network main wallet'
                USING ERRCODE = '23503';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM public.deposit_wallets deposit
        WHERE deposit.id = NEW.deposit_wallet_id
          AND deposit.blockchain_id = NEW.blockchain_id
          AND deposit.wallet_id = NEW.wallet_id
          AND deposit.status = 'active'
    ) THEN
        RAISE EXCEPTION 'history job deposit wallet is not an active deposit wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_history_backfill_deposit_wallet_identity() IS
    'Rule: a history job names an active deposit wallet, or the network''s main wallet, and keeps it. Mechanism: '
    're-check only, before the insert or update. Without it: a history walk could credit the wrong deposit '
    'wallet''s history.';

REVOKE ALL ON FUNCTION public.validate_history_backfill_deposit_wallet_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_history_backfill_deposit_wallet_identity() TO fiatless_runtime;

-- Rule: a history job names an active deposit wallet, or the network's main wallet, and keeps it.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running
--   validate_history_backfill_deposit_wallet_identity.
-- Without it: a history walk could credit the wrong deposit wallet's history.
CREATE OR REPLACE TRIGGER history_backfill_jobs_deposit_wallet_identity BEFORE INSERT OR UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_deposit_wallet_identity();
COMMENT ON TRIGGER history_backfill_jobs_deposit_wallet_identity ON public.history_backfill_jobs IS
    'Rule: a history job names an active deposit wallet, or the network''s main wallet, and keeps it. Mechanism: '
    're-check only: BEFORE INSERT or UPDATE row trigger running validate_history_backfill_deposit_wallet_identity. '
    'Without it: a history walk could credit the wrong deposit wallet''s history.';
