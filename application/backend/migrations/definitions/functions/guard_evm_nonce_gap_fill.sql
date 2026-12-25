-- Rule: a nonce gap fill takes only a nonce below a waiting payout that the gateway never signed, or signed for a
--   failed payout a reorg took; it changes only its status (never its signed bytes) and is never deleted.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: a gap fill could spend a payout's nonce, or its signed bytes change after signing.
CREATE OR REPLACE FUNCTION public.guard_evm_nonce_gap_fill() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'a nonce gap fill is evidence and is never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.id, NEW.blockchain_id, NEW.address, NEW.nonce, NEW.withdrawal_id, NEW.requested_by, NEW.reason,
            NEW.audit_event_id, NEW.created_at)
           IS DISTINCT FROM
           (OLD.id, OLD.blockchain_id, OLD.address, OLD.nonce, OLD.withdrawal_id, OLD.requested_by, OLD.reason,
            OLD.audit_event_id, OLD.created_at) OR
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes)) OR
           (OLD.status IN ('filled', 'refused') AND NEW IS DISTINCT FROM OLD) THEN
            RAISE EXCEPTION 'a nonce gap fill changes only its status, once signed never its bytes'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
            (OLD.status = 'requested' AND NEW.status IN ('signed', 'refused')) OR
            (OLD.status = 'signed' AND NEW.status = 'filled')) THEN
            RAISE EXCEPTION 'invalid nonce gap fill transition % -> %', OLD.status, NEW.status
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF (TG_OP = 'INSERT' OR (NEW.status = 'signed' AND OLD.status = 'requested')) AND (
        NOT EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS waiting
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
             WHERE waiting.withdrawal_id = NEW.withdrawal_id
               AND waiting.blockchain_id = NEW.blockchain_id
               AND waiting.address = NEW.address
               AND waiting.nonce > NEW.nonce
               -- Not on chain yet, or taken by a reorg with the one below it, and sent again.
               AND (waiting.status IN ('broadcast', 'reconciliation_required') OR
                    waiting.status = 'confirmed' AND EXISTS (
                        SELECT 1
                          FROM public.withdrawals AS resent
                          JOIN public.chain_transactions AS reverted ON reverted.id = resent.chain_transaction_id
                         WHERE resent.id = waiting.withdrawal_id
                           AND (resent.status = 'confirmed' OR resent.kind <> 'payout')
                           AND reverted.tx_hash = intent.tx_hash AND reverted.state = 'reverted'))) OR
        EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS ours
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = ours.id AND intent.withdrawal_id = ours.withdrawal_id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce
               -- A failed payout a reorg took is never sent again, so its nonce is free to fill.
               AND NOT EXISTS (
                   SELECT 1
                     FROM public.withdrawals AS payout
                     JOIN public.chain_transactions AS reverted ON reverted.id = payout.chain_transaction_id
                    WHERE payout.id = ours.withdrawal_id
                      AND payout.kind = 'payout' AND payout.status = 'failed'
                      AND reverted.tx_hash = intent.tx_hash AND reverted.state = 'reverted'))) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_evm_nonce_gap_fill() IS
    'Rule: a nonce gap fill takes only a nonce below a waiting payout that the gateway never signed, or signed for '
    'a failed payout a reorg took; it changes only its status (never its signed bytes) and is never deleted. '
    'Mechanism: re-check only, on insert, update and delete. Without it: a gap fill could spend a payout''s nonce, '
    'or its signed bytes change after signing.';

REVOKE ALL ON FUNCTION public.guard_evm_nonce_gap_fill() FROM PUBLIC;

-- Rule: a nonce gap fill takes only a nonce below a waiting payout that the gateway never signed, or signed for a
--   failed payout a reorg took; it changes only its status (never its signed bytes) and is never deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_evm_nonce_gap_fill.
-- Without it: a gap fill could spend a payout's nonce, or its signed bytes change after signing.
CREATE OR REPLACE TRIGGER evm_nonce_gap_fills_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_gap_fills FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_gap_fill();
COMMENT ON TRIGGER evm_nonce_gap_fills_guard ON public.evm_nonce_gap_fills IS
    'Rule: a nonce gap fill takes only a nonce below a waiting payout that the gateway never signed, or signed for '
    'a failed payout a reorg took; it changes only its status (never its signed bytes) and is never deleted. '
    'Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_evm_nonce_gap_fill. '
    'Without it: a gap fill could spend a payout''s nonce, or its signed bytes change after signing.';
