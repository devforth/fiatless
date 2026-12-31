-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, and is released
--   only once nothing the payout signed can land, once the chain confirmed its own transaction, or to be taken again by
--   the same payout for another version of the send that holds it.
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
        WHEN 'failed_by_operator' THEN
            IF NOT public.payout_can_land_no_more(NEW.withdrawal_id)
               OR public.bitcoin_payout_coin_spender(NEW.withdrawal_id, NEW.blockchain_id, TRUE) IS NOT NULL THEN
                RAISE EXCEPTION 'a payout hold is released as failed by an operator only once nothing it signed can land and no transaction that spent its coins paid it'
                    USING ERRCODE = '55000';
            END IF;
        WHEN 'paid_by_another_transaction' THEN
            IF NOT EXISTS (
                SELECT 1
                  FROM public.withdrawals AS withdrawal
                 WHERE withdrawal.id = NEW.withdrawal_id
                   AND withdrawal.status = 'confirmed'
                   AND public.payout_can_land_no_more(withdrawal.id)
                   AND public.payout_is_paid_by(withdrawal.id, withdrawal.chain_transaction_id)) THEN
                RAISE EXCEPTION 'a payout hold is released as paid by another transaction only once the payout is confirmed on a transaction that paid it and nothing it signed can land'
                    USING ERRCODE = '55000';
            END IF;
        WHEN 'resigned_over_the_same_coins', 'resigned_at_the_same_account_sequence' THEN NULL;
        ELSE
            IF NOT public.payout_can_land_no_more(NEW.withdrawal_id) AND NOT EXISTS (
                SELECT 1
                  FROM public.signed_transaction_intents AS own
                  JOIN public.chain_transactions AS landed
                    ON landed.blockchain_id = own.blockchain_id AND landed.tx_hash = own.tx_hash
                 WHERE own.withdrawal_id = NEW.withdrawal_id AND landed.state = 'confirmed') THEN
                RAISE EXCEPTION 'a payout hold is released only once nothing the payout signed can land or its own transaction is confirmed'
                    USING ERRCODE = '55000';
            END IF;
        END CASE;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();
