-- Rule: an EVM address's nonce state is never deleted, keeps its identity, and moves only forward, one version per
--   update, its observation time never back.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a nonce could be allocated twice after the state stepped back.
CREATE OR REPLACE FUNCTION public.protect_evm_nonce_state() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce state cannot be deleted while allocations may exist'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce state identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.next_nonce < OLD.next_nonce OR NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'EVM nonce state updates require a monotonic nonce and exactly one new version'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM nonce state observation time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_evm_nonce_state() IS
    'Rule: an EVM address''s nonce state is never deleted, keeps its identity, and moves only forward, one version '
    'per update, its observation time never back. Mechanism: re-check only, before the update or delete. Without '
    'it: a nonce could be allocated twice after the state stepped back.';

REVOKE ALL ON FUNCTION public.protect_evm_nonce_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_evm_nonce_state() TO fiatless_runtime;

-- Rule: an EVM address's nonce state is never deleted, keeps its identity, and moves only forward, one version per
--   update, its observation time never back.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_evm_nonce_state.
-- Without it: a nonce could be allocated twice after the state stepped back.
CREATE OR REPLACE TRIGGER evm_account_nonce_states_identity_guard BEFORE DELETE OR UPDATE ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_state();
COMMENT ON TRIGGER evm_account_nonce_states_identity_guard ON public.evm_account_nonce_states IS
    'Rule: an EVM address''s nonce state is never deleted, keeps its identity, and moves only forward, one version '
    'per update, its observation time never back. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger '
    'running protect_evm_nonce_state. Without it: a nonce could be allocated twice after the state stepped back.';
