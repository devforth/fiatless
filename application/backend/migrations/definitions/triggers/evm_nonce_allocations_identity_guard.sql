-- Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed and
--   broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that another
--   transaction took its nonce.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_evm_nonce_allocation.
-- Without it: one nonce could be signed for twice, or a live payout's nonce handed on.
CREATE TRIGGER evm_nonce_allocations_identity_guard BEFORE DELETE OR UPDATE ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_allocation();
COMMENT ON TRIGGER evm_nonce_allocations_identity_guard ON public.evm_nonce_allocations IS
    'Rule: an EVM nonce allocation is never deleted or reused, keeps its identity and fences, records its signed '
    'and broadcast times once, ends immutable and is replaced only on proof below the followed reorg depth that '
    'another transaction took its nonce. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_evm_nonce_allocation. Without it: one nonce could be signed for twice, or a live payout''s nonce '
    'handed on.';
