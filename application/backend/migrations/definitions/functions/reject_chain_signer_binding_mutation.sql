-- Rule: a treasury binding never changes or goes, except by the audited re-bind.
-- Mechanism: reject, before the update or delete.
-- Without it: the treasury address could move without its revision and checks.
CREATE OR REPLACE FUNCTION public.reject_chain_signer_binding_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.blockchain_id = OLD.blockchain_id AND NEW.created_at = OLD.created_at
       AND EXISTS (
           SELECT 1 FROM public.chain_signer_binding_revisions AS revision
            WHERE revision.blockchain_id = OLD.blockchain_id
              AND revision.created_at = transaction_timestamp()
              AND revision.revision = (SELECT max(newest.revision) FROM public.chain_signer_binding_revisions AS newest
                                        WHERE newest.blockchain_id = OLD.blockchain_id)
              AND (revision.previous_signer_profile, revision.previous_derivation_scheme, revision.previous_coin_type,
                   revision.previous_main_address, revision.previous_main_derivation_path)
                  = (OLD.signer_profile, OLD.derivation_scheme, OLD.coin_type, OLD.main_address,
                     OLD.main_derivation_path)
              AND (revision.signer_profile, revision.derivation_scheme, revision.coin_type, revision.main_address,
                   revision.main_derivation_path, revision.created_by, revision.change_reason)
                  = (NEW.signer_profile, NEW.derivation_scheme, NEW.coin_type, NEW.main_address,
                     NEW.main_derivation_path, NEW.created_by, NEW.change_reason)) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'chain signer bindings are immutable; provision a reviewed binding before activation'
        USING ERRCODE = '55000';
END;
$$;

COMMENT ON FUNCTION public.reject_chain_signer_binding_mutation() IS
    'Rule: a treasury binding never changes or goes, except by the audited re-bind. Mechanism: reject, before the '
    'update or delete. Without it: the treasury address could move without its revision and checks.';

REVOKE ALL ON FUNCTION public.reject_chain_signer_binding_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_signer_binding_mutation() TO fiatless_runtime;

-- Rule: a treasury binding never changes or goes, except by the audited re-bind.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_chain_signer_binding_mutation.
-- Without it: the treasury address could move without its revision and checks.
CREATE OR REPLACE TRIGGER chain_signer_bindings_immutable BEFORE DELETE OR UPDATE ON public.chain_signer_bindings FOR EACH ROW EXECUTE FUNCTION public.reject_chain_signer_binding_mutation();
COMMENT ON TRIGGER chain_signer_bindings_immutable ON public.chain_signer_bindings IS
    'Rule: a treasury binding never changes or goes, except by the audited re-bind. Mechanism: reject: BEFORE '
    'DELETE or UPDATE row trigger running reject_chain_signer_binding_mutation. Without it: the treasury address '
    'could move without its revision and checks.';
