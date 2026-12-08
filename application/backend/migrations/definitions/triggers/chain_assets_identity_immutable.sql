-- Rule: a chain asset's identity never changes and an asset is never deleted.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_chain_asset_identity_mutation.
-- Without it: postings and holds would point at an asset that changed under them.
CREATE TRIGGER chain_assets_identity_immutable BEFORE DELETE OR UPDATE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.reject_chain_asset_identity_mutation();
COMMENT ON TRIGGER chain_assets_identity_immutable ON public.chain_assets IS
    'Rule: a chain asset''s identity never changes and an asset is never deleted. Mechanism: reject: BEFORE DELETE '
    'or UPDATE row trigger running reject_chain_asset_identity_mutation. Without it: postings and holds would point'
    ' at an asset that changed under them.';
