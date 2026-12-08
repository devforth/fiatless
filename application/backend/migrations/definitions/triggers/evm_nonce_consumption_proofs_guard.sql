-- Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, never
--   changed or deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running
--   guard_evm_nonce_consumption_proof.
-- Without it: a payout could be replaced on a proof that was later rewritten.
CREATE TRIGGER evm_nonce_consumption_proofs_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_consumption_proofs FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_consumption_proof();
COMMENT ON TRIGGER evm_nonce_consumption_proofs_guard ON public.evm_nonce_consumption_proofs IS
    'Rule: a nonce consumption proof is evidence: written only at a canonical block the chain has confirmed, never '
    'changed or deleted. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_evm_nonce_consumption_proof. Without it: a payout could be replaced on a proof that was later rewritten.';
