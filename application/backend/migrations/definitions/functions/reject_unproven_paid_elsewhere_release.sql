-- Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the confirmed
--   transaction that spent its coins and paid its destination.
-- Mechanism: reject, before the update that releases it.
-- Without it: a payout's hold could be released while nothing paid it.
CREATE OR REPLACE FUNCTION public.reject_unproven_paid_elsewhere_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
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
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_unproven_paid_elsewhere_release() IS
    'Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the '
    'confirmed transaction that spent its coins and paid its destination. Mechanism: reject, before the update that'
    ' releases it. Without it: a payout''s hold could be released while nothing paid it.';

REVOKE ALL ON FUNCTION public.reject_unproven_paid_elsewhere_release() FROM PUBLIC;

-- Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the confirmed
--   transaction that spent its coins and paid its destination.
-- Mechanism: reject: BEFORE UPDATE row trigger, when ((((old.status)::text = 'active'::text) AND
--   ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text =
--   'paid_by_another_transaction'::text))), running reject_unproven_paid_elsewhere_release.
-- Without it: a payout's hold could be released while nothing paid it.
CREATE OR REPLACE TRIGGER withdrawal_reservations_paid_by_another_transaction_guard BEFORE UPDATE ON public.withdrawal_reservations FOR EACH ROW WHEN ((((old.status)::text = 'active'::text) AND ((new.status)::text = 'released'::text) AND ((new.release_reason_code)::text = 'paid_by_another_transaction'::text))) EXECUTE FUNCTION public.reject_unproven_paid_elsewhere_release();
COMMENT ON TRIGGER withdrawal_reservations_paid_by_another_transaction_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is released as paid by another transaction only once the payout is confirmed on the '
    'confirmed transaction that spent its coins and paid its destination. Mechanism: reject: BEFORE UPDATE row '
    'trigger, when ((((old.status)::text = ''active''::text) AND ((new.status)::text = ''released''::text) AND '
    '((new.release_reason_code)::text = ''paid_by_another_transaction''::text))), running '
    'reject_unproven_paid_elsewhere_release. Without it: a payout''s hold could be released while nothing paid it.';
