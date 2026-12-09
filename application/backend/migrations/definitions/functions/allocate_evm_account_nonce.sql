-- Rule: an EVM payout's nonce is the next one of its address's nonce state, taken by the signing claim that holds
--   the payout's live lease, and the state moves past it in the same insert.
-- Mechanism: row lock on the payout and on the address's nonce state while the allocation is written.
-- Without it: two payouts could sign with one nonce, or a stale worker could sign after its lease ended.
CREATE OR REPLACE FUNCTION public.allocate_evm_account_nonce() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    current_withdrawal_status text;
    current_withdrawal_fence BIGINT;
    current_withdrawal_owner text;
    current_lease_expires_at TIMESTAMPTZ;
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_withdrawal_status, current_withdrawal_fence, current_withdrawal_owner,
           current_lease_expires_at
      FROM public.withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_withdrawal_status <> 'signing' OR
       current_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_withdrawal_owner IS DISTINCT FROM NEW.allocated_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'EVM nonce allocation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT next_nonce, version
      INTO current_nonce, current_version
      FROM public.evm_account_nonce_states
     WHERE id = NEW.nonce_state_id
       AND blockchain_id = NEW.blockchain_id
       AND address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match allocation'
            USING ERRCODE = '23503';
    END IF;

    NEW.nonce := current_nonce;
    NEW.allocation_fencing_token := current_version + 1;
    UPDATE public.evm_account_nonce_states
       SET next_nonce = current_nonce + 1,
           version = current_version + 1,
           updated_at = clock_timestamp()
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.allocate_evm_account_nonce() IS
    'Rule: an EVM payout''s nonce is the next one of its address''s nonce state, taken by the signing claim that '
    'holds the payout''s live lease, and the state moves past it in the same insert. Mechanism: row lock on the '
    'payout and on the address''s nonce state while the allocation is written. Without it: two payouts could sign '
    'with one nonce, or a stale worker could sign after its lease ended.';

REVOKE ALL ON FUNCTION public.allocate_evm_account_nonce() FROM PUBLIC;
GRANT ALL ON FUNCTION public.allocate_evm_account_nonce() TO fiatless_runtime;

-- Rule: an EVM payout's nonce is the next one of its address's nonce state, taken by the signing claim that holds
--   the payout's live lease, and the state moves past it in the same insert.
-- Mechanism: row lock: BEFORE INSERT row trigger running allocate_evm_account_nonce.
-- Without it: two payouts could sign with one nonce, or a stale worker could sign after its lease ended.
CREATE OR REPLACE TRIGGER evm_nonce_allocations_allocator BEFORE INSERT ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.allocate_evm_account_nonce();
COMMENT ON TRIGGER evm_nonce_allocations_allocator ON public.evm_nonce_allocations IS
    'Rule: an EVM payout''s nonce is the next one of its address''s nonce state, taken by the signing claim that '
    'holds the payout''s live lease, and the state moves past it in the same insert. Mechanism: row lock: BEFORE '
    'INSERT row trigger running allocate_evm_account_nonce. Without it: two payouts could sign with one nonce, or a'
    ' stale worker could sign after its lease ended.';
