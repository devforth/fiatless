-- Rule: a chain's codec identity never changes.
-- Mechanism: reject, before the update.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE FUNCTION public.reject_chain_codec_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id OR OLD.code IS DISTINCT FROM NEW.code THEN
        RAISE EXCEPTION 'chain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_chain_codec_identity_mutation() IS
    'Rule: a chain''s codec identity never changes. Mechanism: reject, before the update. Without it: addresses and'
    ' hashes stored under one codec would be read under another.';

REVOKE ALL ON FUNCTION public.reject_chain_codec_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_codec_identity_mutation() TO fiatless_runtime;

-- Rule: a chain's codec identity never changes.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_chain_codec_identity_mutation.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE TRIGGER chains_codec_identity_immutable BEFORE UPDATE ON public.chains FOR EACH ROW EXECUTE FUNCTION public.reject_chain_codec_identity_mutation();
COMMENT ON TRIGGER chains_codec_identity_immutable ON public.chains IS
    'Rule: a chain''s codec identity never changes. Mechanism: reject: BEFORE UPDATE row trigger running '
    'reject_chain_codec_identity_mutation. Without it: addresses and hashes stored under one codec would be read '
    'under another.';
