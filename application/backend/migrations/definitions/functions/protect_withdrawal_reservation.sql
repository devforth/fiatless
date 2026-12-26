-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is released
--   for a consumed nonce only once the nonce is proven taken.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.ledger_account_id IS DISTINCT FROM OLD.ledger_account_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    -- Released for a consumed nonce only once its payout's allocation is proven replaced.
    IF NEW.status = 'released' AND OLD.status = 'active' AND
       NEW.release_reason_code = 'nonce_consumed_elsewhere' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
           AND allocation.status = 'replaced'
    ) THEN
        RAISE EXCEPTION 'a payout hold is released for a consumed nonce only once its nonce is proven taken'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_reservation() IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is '
    'released for a consumed nonce only once the nonce is proven taken. Mechanism: re-check only, before the update '
    'or delete. Without it: a hold could be released while its payout can still spend it, so the money is spent '
    'twice.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_reservation() TO fiatless_runtime;

-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is released
--   for a consumed nonce only once the nonce is proven taken.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_withdrawal_reservation.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE OR REPLACE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_identity_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is '
    'released for a consumed nonce only once the nonce is proven taken. Mechanism: re-check only: BEFORE DELETE or '
    'UPDATE row trigger running protect_withdrawal_reservation. Without it: a hold could be released while its '
    'payout can still spend it, so the money is spent twice.';
