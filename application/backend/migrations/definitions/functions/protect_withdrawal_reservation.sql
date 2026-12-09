-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is consumed
--   only by its matching settlement debit within the held amount, and is released for a consumed nonce only once
--   the nonce is proven taken.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction text;
    posting_role text;
    posting_source text;
    reincluded_succeeded BOOLEAN := FALSE;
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
    IF OLD.status = 'released' AND NEW.status = 'consumed' AND
       OLD.release_reason_code = 'protocol_execution_failed' THEN
        reincluded_succeeded := EXISTS (
            SELECT 1
              FROM public.withdrawals AS withdrawal
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = 'confirmed');
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD AND NOT reincluded_succeeded THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('consumed', 'released')) OR reincluded_succeeded
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT ledger_account_id, withdrawal_id, blockchain_id, chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_blockchain, posting_asset, posting_amount, posting_direction, posting_role, posting_source
          FROM public.ledger_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.ledger_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           (posting_amount > NEW.amount AND NOT (
               -- An OP-stack L1 fee, or a Solana account's rent, can outgrow its hold after signing: the overrun is
               -- named, never refused.
               NEW.purpose IN ('network_fee', 'account_rent') AND EXISTS (
                   SELECT 1
                     FROM public.withdrawals AS withdrawal
                     JOIN public.treasury_incidents AS incident
                       ON incident.chain_transaction_id = withdrawal.chain_transaction_id
                      AND incident.blockchain_id = withdrawal.blockchain_id
                    WHERE withdrawal.id = NEW.withdrawal_id
                      AND incident.chain_asset_id = NEW.chain_asset_id
                      AND incident.kind = CASE NEW.purpose WHEN 'network_fee' THEN 'fee_hold_overrun'
                                                           ELSE 'rent_hold_overrun' END
                      AND incident.amount = NEW.amount - posting_amount))) OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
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
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is '
    'consumed only by its matching settlement debit within the held amount, and is released for a consumed nonce '
    'only once the nonce is proven taken. Mechanism: re-check only, before the update or delete. Without it: a hold'
    ' could be released while its payout can still spend it, so the money is spent twice.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_reservation() TO fiatless_runtime;

-- Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is consumed
--   only by its matching settlement debit within the held amount, and is released for a consumed nonce only once
--   the nonce is proven taken.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_withdrawal_reservation.
-- Without it: a hold could be released while its payout can still spend it, so the money is spent twice.
CREATE OR REPLACE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_identity_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is never deleted, keeps its identity and amount, moves only along its lifecycle, is '
    'consumed only by its matching settlement debit within the held amount, and is released for a consumed nonce '
    'only once the nonce is proven taken. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_withdrawal_reservation. Without it: a hold could be released while its payout can still spend it, so '
    'the money is spent twice.';
