-- Rule: an EVM address's nonce state is never deleted, keeps its identity, and moves only forward, one version per
--   update, its observation time never back.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_evm_nonce_state.
-- Without it: a nonce could be allocated twice after the state stepped back.
CREATE TRIGGER evm_account_nonce_states_identity_guard BEFORE DELETE OR UPDATE ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_state();
COMMENT ON TRIGGER evm_account_nonce_states_identity_guard ON public.evm_account_nonce_states IS
    'Rule: an EVM address''s nonce state is never deleted, keeps its identity, and moves only forward, one version '
    'per update, its observation time never back. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger '
    'running protect_evm_nonce_state. Without it: a nonce could be allocated twice after the state stepped back.';
