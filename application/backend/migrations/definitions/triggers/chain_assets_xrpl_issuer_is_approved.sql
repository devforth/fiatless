-- Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an
--   issuer approved on its network.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_xrpl_issued_asset_issuer.
-- Without it: the gateway could hold, or pay out, an unapproved issuer's paper.
CREATE TRIGGER chain_assets_xrpl_issuer_is_approved BEFORE INSERT ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.validate_xrpl_issued_asset_issuer();
COMMENT ON TRIGGER chain_assets_xrpl_issuer_is_approved ON public.chain_assets IS
    'Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an '
    'issuer approved on its network. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_xrpl_issued_asset_issuer. Without it: the gateway could hold, or pay out, an unapproved issuer''s '
    'paper.';
