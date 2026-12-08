-- Rule: an account nonce state belongs to an EVM network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE OF blockchain_id row trigger running
--   validate_evm_nonce_state_network.
-- Without it: a nonce lane could be opened on a family that has none.
CREATE TRIGGER evm_account_nonce_states_network_guard BEFORE INSERT OR UPDATE OF blockchain_id ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.validate_evm_nonce_state_network();
COMMENT ON TRIGGER evm_account_nonce_states_network_guard ON public.evm_account_nonce_states IS
    'Rule: an account nonce state belongs to an EVM network. Mechanism: re-check only: BEFORE INSERT or UPDATE OF '
    'blockchain_id row trigger running validate_evm_nonce_state_network. Without it: a nonce lane could be opened '
    'on a family that has none.';
