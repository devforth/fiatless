-- Rule: a blockchain's codec identity never changes.
-- Mechanism: reject, before the update.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE FUNCTION public.reject_blockchain_codec_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.chain_id IS DISTINCT FROM NEW.chain_id
        OR OLD.network IS DISTINCT FROM NEW.network THEN
        RAISE EXCEPTION 'blockchain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_blockchain_codec_identity_mutation() IS
    'Rule: a blockchain''s codec identity never changes. Mechanism: reject, before the update. Without it: '
    'addresses and hashes stored under one codec would be read under another.';

REVOKE ALL ON FUNCTION public.reject_blockchain_codec_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_blockchain_codec_identity_mutation() TO fiatless_runtime;

-- Rule: a blockchain's codec identity never changes.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_blockchain_codec_identity_mutation.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE TRIGGER blockchains_codec_identity_immutable BEFORE UPDATE ON public.blockchains FOR EACH ROW EXECUTE FUNCTION public.reject_blockchain_codec_identity_mutation();
COMMENT ON TRIGGER blockchains_codec_identity_immutable ON public.blockchains IS
    'Rule: a blockchain''s codec identity never changes. Mechanism: reject: BEFORE UPDATE row trigger running '
    'reject_blockchain_codec_identity_mutation. Without it: addresses and hashes stored under one codec would be '
    'read under another.';
