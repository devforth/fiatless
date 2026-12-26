-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is released
--   for a consumed nonce, for coins spent elsewhere or as paid by another transaction only once that is proven.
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
    IF (NEW.id, NEW.withdrawal_id, NEW.ledger_account_id, NEW.blockchain_id, NEW.chain_asset_id, NEW.purpose,
        NEW.generation, NEW.amount, NEW.withdrawal_fencing_token, NEW.reservation_token, NEW.reserved_by,
        NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.withdrawal_id, OLD.ledger_account_id, OLD.blockchain_id, OLD.chain_asset_id, OLD.purpose,
        OLD.generation, OLD.amount, OLD.withdrawal_fencing_token, OLD.reservation_token, OLD.reserved_by,
        OLD.created_at) THEN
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
    -- A release that says the money can no longer leave by this payout's own transaction proves it.
    IF OLD.status = 'active' AND NEW.status = 'released' THEN
        CASE NEW.release_reason_code
        WHEN 'nonce_consumed_elsewhere' THEN
            IF NOT EXISTS (
                SELECT 1
                  FROM public.evm_nonce_allocations AS allocation
                 WHERE allocation.withdrawal_id = NEW.withdrawal_id
                   AND allocation.blockchain_id = NEW.blockchain_id
                   AND allocation.status = 'replaced') THEN
                RAISE EXCEPTION 'a payout hold is released for a consumed nonce only once its nonce is proven taken'
                    USING ERRCODE = '55000';
            END IF;
        WHEN 'coins_spent_elsewhere' THEN
            IF public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id, FALSE) IS NULL
               OR public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id, TRUE) IS NOT NULL THEN
                RAISE EXCEPTION 'a payout hold is released for coins spent elsewhere only once a confirmed transaction that is none of its versions spent one of its coins, and none paid its destination the amount'
                    USING ERRCODE = '55000';
            END IF;
        WHEN 'paid_by_another_transaction' THEN
            IF NOT EXISTS (
                SELECT 1
                  FROM public.withdrawals AS withdrawal
                  JOIN public.chain_transactions AS spender
                    ON spender.id = withdrawal.chain_transaction_id
                   AND spender.blockchain_id = withdrawal.blockchain_id
                 WHERE withdrawal.id = NEW.withdrawal_id
                   AND withdrawal.status = 'confirmed'
                   AND spender.tx_hash = public.bitcoin_payout_coin_spender(withdrawal.id, withdrawal.blockchain_id, TRUE)) THEN
                RAISE EXCEPTION 'a payout hold is released as paid by another transaction only once the payout is confirmed on the confirmed transaction that spent its coins and paid its destination the amount'
                    USING ERRCODE = '55000';
            END IF;
        ELSE NULL;
        END CASE;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_reservation() IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is '
    'released for a consumed nonce, for coins spent elsewhere or as paid by another transaction only once that is '
    'proven. Mechanism: re-check only, before the update or delete. Without it: a hold could be released while its '
    'payout can still spend it, so the money is spent twice.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_reservation() TO fiatless_runtime;

-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is released
--   for a consumed nonce, for coins spent elsewhere or as paid by another transaction only once that is proven.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_withdrawal_reservation.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE OR REPLACE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_identity_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is '
    'released for a consumed nonce, for coins spent elsewhere or as paid by another transaction only once that is '
    'proven. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_withdrawal_reservation. '
    'Without it: a hold could be released while its payout can still spend it, so the money is spent twice.';
