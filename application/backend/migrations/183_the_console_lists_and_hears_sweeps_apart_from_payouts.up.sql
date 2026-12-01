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

-- Internal moves are never pruned: a network's newest sweeps and top-ups, its last confirmed sweep and the payouts by
-- reference (where every internal move's NULL would sort first) are each read by index, never past them.
CREATE INDEX idx_withdrawals_internal_moves ON public.withdrawals USING btree (blockchain_id, created_at DESC, id DESC)
    WHERE kind <> 'payout';
CREATE INDEX idx_withdrawals_last_sweep ON public.withdrawals USING btree (blockchain_id, completed_at DESC)
    WHERE kind = 'sweep' AND status = 'confirmed';
CREATE INDEX idx_withdrawals_payout_reference ON public.withdrawals USING btree (external_id, id)
    WHERE kind = 'payout';

-- A trigger's one argument names what changed where its table alone would not.
CREATE OR REPLACE FUNCTION public.notify_console_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- No row data, no dynamic SQL, a bounded payload: it runs inside money writes and must not fail them.
    PERFORM pg_catalog.pg_notify('console_changes',
        pg_catalog.json_build_object('t', COALESCE(TG_ARGV[0], TG_TABLE_NAME))::text);
    RETURN NULL;
END;
$$;

-- A sweep or a gas top-up tells the console as an internal move: payout pages never wake for one.
DROP TRIGGER withdrawals_console_notify ON public.withdrawals;
DROP TRIGGER withdrawals_console_notify_update ON public.withdrawals;

CREATE TRIGGER withdrawals_console_notify
    AFTER INSERT ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind = 'payout')
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER withdrawals_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
                    next_attempt_at, last_attempt_at, last_error, failure_code, failure_message,
                    broadcast_at, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind = 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts,
           OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
           OLD.failure_message, OLD.broadcast_at, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts,
           NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code,
           NEW.failure_message, NEW.broadcast_at, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER withdrawals_internal_move_console_notify
    AFTER INSERT ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind <> 'payout')
    EXECUTE FUNCTION public.notify_console_change('internal_moves');

CREATE TRIGGER withdrawals_internal_move_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, last_error, failure_code, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN (NEW.kind <> 'payout' AND
          (OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.last_error, OLD.failure_code, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.last_error, NEW.failure_code, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change('internal_moves');

COMMIT;
