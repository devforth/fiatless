BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Sweeps and gas top-ups finish beside payouts and are never pruned: the newest payouts, and the newest finish of
-- one kind, are read by index instead of past every internal move.
DROP INDEX public.idx_withdrawals_listing;
CREATE INDEX idx_withdrawals_listing ON public.withdrawals USING btree (created_at DESC, id DESC)
    WHERE kind = 'payout';

DROP INDEX public.idx_withdrawals_completed;
CREATE INDEX idx_withdrawals_completed ON public.withdrawals USING btree (blockchain_id, kind, completed_at)
    WHERE completed_at IS NOT NULL;

COMMIT;
