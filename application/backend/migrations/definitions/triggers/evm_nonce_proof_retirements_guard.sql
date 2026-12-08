-- Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a
--   retirement never changes.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_evm_nonce_proof_retirement.
-- Without it: a proof that a nonce was taken could be withdrawn without a better answer.
CREATE TRIGGER evm_nonce_proof_retirements_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_proof_retirements FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_proof_retirement();
COMMENT ON TRIGGER evm_nonce_proof_retirements_guard ON public.evm_nonce_proof_retirements IS
    'Rule: a kept nonce answer is retired only by a lower answer at a newer canonical confirmed block, and a '
    'retirement never changes. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_evm_nonce_proof_retirement. Without it: a proof that a nonce was taken could be withdrawn without a '
    'better answer.';
