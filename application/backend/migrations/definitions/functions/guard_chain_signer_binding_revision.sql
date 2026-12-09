-- Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it
--   stands.
-- Mechanism: re-check only, on insert, update and delete.
-- Without it: the history of which address held the treasury could be rewritten or forked.
CREATE OR REPLACE FUNCTION public.guard_chain_signer_binding_revision() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'treasury binding revisions are append-only'
            USING ERRCODE = '55000';
    END IF;
    NEW.created_at := transaction_timestamp();
    IF NEW.revision IS DISTINCT FROM COALESCE((
           SELECT max(revision) FROM public.chain_signer_binding_revisions
            WHERE blockchain_id = NEW.blockchain_id), 0) + 1
       OR NOT EXISTS (
           SELECT 1 FROM public.chain_signer_bindings AS bound
            WHERE bound.blockchain_id = NEW.blockchain_id
              AND (bound.signer_profile, bound.derivation_scheme, bound.coin_type, bound.main_address,
                   bound.main_derivation_path)
                  = (NEW.previous_signer_profile, NEW.previous_derivation_scheme, NEW.previous_coin_type,
                     NEW.previous_main_address, NEW.previous_main_derivation_path)) THEN
        RAISE EXCEPTION 'a treasury binding revision follows the newest one and the binding as it stands'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_revision_follows_the_binding';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.guard_chain_signer_binding_revision() IS
    'Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it '
    'stands. Mechanism: re-check only, on insert, update and delete. Without it: the history of which address held '
    'the treasury could be rewritten or forked.';

REVOKE ALL ON FUNCTION public.guard_chain_signer_binding_revision() FROM PUBLIC;
GRANT ALL ON FUNCTION public.guard_chain_signer_binding_revision() TO fiatless_runtime;

-- Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it
--   stands.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running
--   guard_chain_signer_binding_revision.
-- Without it: the history of which address held the treasury could be rewritten or forked.
CREATE OR REPLACE TRIGGER chain_signer_binding_revisions_append_only BEFORE INSERT OR DELETE OR UPDATE ON public.chain_signer_binding_revisions FOR EACH ROW EXECUTE FUNCTION public.guard_chain_signer_binding_revision();
COMMENT ON TRIGGER chain_signer_binding_revisions_append_only ON public.chain_signer_binding_revisions IS
    'Rule: treasury binding revisions are append-only, and each follows the newest revision and the binding as it '
    'stands. Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running '
    'guard_chain_signer_binding_revision. Without it: the history of which address held the treasury could be '
    'rewritten or forked.';
