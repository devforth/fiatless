-- Rule: a chain's codec identity never changes.
-- Mechanism: reject: BEFORE UPDATE row trigger running reject_chain_codec_identity_mutation.
-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE TRIGGER chains_codec_identity_immutable BEFORE UPDATE ON public.chains FOR EACH ROW EXECUTE FUNCTION public.reject_chain_codec_identity_mutation();
COMMENT ON TRIGGER chains_codec_identity_immutable ON public.chains IS
    'Rule: a chain''s codec identity never changes. Mechanism: reject: BEFORE UPDATE row trigger running '
    'reject_chain_codec_identity_mutation. Without it: addresses and hashes stored under one codec would be read '
    'under another.';
