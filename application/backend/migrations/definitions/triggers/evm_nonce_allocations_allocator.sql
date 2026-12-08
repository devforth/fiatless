-- Rule: an EVM payout's nonce is the next one of its address's nonce state, taken by the signing claim that holds
--   the payout's live lease, and the state moves past it in the same insert.
-- Mechanism: row lock: BEFORE INSERT row trigger running allocate_evm_account_nonce.
-- Without it: two payouts could sign with one nonce, or a stale worker could sign after its lease ended.
CREATE TRIGGER evm_nonce_allocations_allocator BEFORE INSERT ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.allocate_evm_account_nonce();
COMMENT ON TRIGGER evm_nonce_allocations_allocator ON public.evm_nonce_allocations IS
    'Rule: an EVM payout''s nonce is the next one of its address''s nonce state, taken by the signing claim that '
    'holds the payout''s live lease, and the state moves past it in the same insert. Mechanism: row lock: BEFORE '
    'INSERT row trigger running allocate_evm_account_nonce. Without it: two payouts could sign with one nonce, or a'
    ' stale worker could sign after its lease ended.';
