-- Rule: an account nonce state belongs to an EVM network.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a nonce lane could be opened on a family that has none.
CREATE OR REPLACE FUNCTION public.validate_evm_nonce_state_network() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_runtime_identities AS identity
         WHERE identity.blockchain_id = NEW.blockchain_id
           AND identity.namespace = 'eip155'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires an EVM network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_evm_nonce_state_network() IS
    'Rule: an account nonce state belongs to an EVM network. Mechanism: re-check only, before the insert or update.'
    ' Without it: a nonce lane could be opened on a family that has none.';

REVOKE ALL ON FUNCTION public.validate_evm_nonce_state_network() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_evm_nonce_state_network() TO fiatless_runtime;

-- Rule: an account nonce state belongs to an EVM network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE OF blockchain_id row trigger running
--   validate_evm_nonce_state_network.
-- Without it: a nonce lane could be opened on a family that has none.
CREATE OR REPLACE TRIGGER evm_account_nonce_states_network_guard BEFORE INSERT OR UPDATE OF blockchain_id ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.validate_evm_nonce_state_network();
COMMENT ON TRIGGER evm_account_nonce_states_network_guard ON public.evm_account_nonce_states IS
    'Rule: an account nonce state belongs to an EVM network. Mechanism: re-check only: BEFORE INSERT or UPDATE OF '
    'blockchain_id row trigger running validate_evm_nonce_state_network. Without it: a nonce lane could be opened '
    'on a family that has none.';
