-- Rule: a blockchain's codec identity never changes.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_blockchain_codec_identity_mutation.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE TRIGGER blockchains_codec_identity_immutable BEFORE UPDATE ON public.blockchains FOR EACH ROW EXECUTE FUNCTION public.reject_blockchain_codec_identity_mutation();
COMMENT ON TRIGGER blockchains_codec_identity_immutable ON public.blockchains IS
    'Rule: a blockchain''s codec identity never changes. Mechanism: reject: BEFORE UPDATE row trigger running '
    'reject_blockchain_codec_identity_mutation. Without it: addresses and hashes stored under one codec would be '
    'read under another.';
