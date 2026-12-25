-- Rule: a signed intent is written only by the payout's live signing claim, and an EVM one only over the live nonce
--   allocation of that claim.
-- Mechanism: row lock on the payout, before the insert.
-- Without it: a worker that lost its lease could sign, or an EVM payout sign with a nonce it does not hold.
CREATE OR REPLACE FUNCTION public.validate_signed_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    nonce_status text;
    nonce_withdrawal_fence BIGINT;
    nonce_owner text;
BEGIN
    IF NOT public.withdrawal_lease_is_live(NEW.withdrawal_id, NEW.blockchain_id,
                                           NEW.withdrawal_fencing_token, NEW.signed_by) THEN
        RAISE EXCEPTION 'signed transaction intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.protocol = 'evm' THEN
        SELECT status, withdrawal_fencing_token, allocated_by
          INTO nonce_status, nonce_withdrawal_fence, nonce_owner
          FROM public.evm_nonce_allocations
         WHERE id = NEW.evm_nonce_allocation_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR nonce_status NOT IN ('allocated', 'reconciliation_required') OR
           nonce_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           nonce_owner IS DISTINCT FROM NEW.signed_by THEN
            RAISE EXCEPTION 'signed EVM transaction requires its live immutable nonce allocation'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_signed_transaction_intent() IS
    'Rule: a signed intent is written only by the payout''s live signing claim, and an EVM one only over the live '
    'nonce allocation of that claim. Mechanism: row lock on the payout, before the insert. Without it: a worker '
    'that lost its lease could sign, or an EVM payout sign with a nonce it does not hold.';

REVOKE ALL ON FUNCTION public.validate_signed_transaction_intent() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_signed_transaction_intent() TO fiatless_runtime;

-- Rule: a signed intent is written only by the payout's live signing claim, and an EVM one only over the live nonce
--   allocation of that claim.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_signed_transaction_intent.
-- Without it: a worker that lost its lease could sign, or an EVM payout sign with a nonce it does not hold.
CREATE OR REPLACE TRIGGER signed_transaction_intents_insert_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_signed_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_insert_guard ON public.signed_transaction_intents IS
    'Rule: a signed intent is written only by the payout''s live signing claim, and an EVM one only over the live '
    'nonce allocation of that claim. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_signed_transaction_intent. Without it: a worker that lost its lease could sign, or an EVM payout sign'
    ' with a nonce it does not hold.';
