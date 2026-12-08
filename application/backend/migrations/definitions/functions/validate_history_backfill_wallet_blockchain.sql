-- Rule: a history backfill job's wallet belongs to its network.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a history walk could read one network's address on another.
CREATE OR REPLACE FUNCTION public.validate_history_backfill_wallet_blockchain() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM public.wallets w
        JOIN public.wallet_meta wm ON wm.id = w.meta_id
        WHERE w.id = NEW.wallet_id
          AND wm.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'history backfill wallet % does not belong to blockchain %',
            NEW.wallet_id, NEW.blockchain_id
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_history_backfill_wallet_blockchain() IS
    'Rule: a history backfill job''s wallet belongs to its network. Mechanism: re-check only, before the insert or '
    'update. Without it: a history walk could read one network''s address on another.';

REVOKE ALL ON FUNCTION public.validate_history_backfill_wallet_blockchain() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_history_backfill_wallet_blockchain() TO fiatless_runtime;
