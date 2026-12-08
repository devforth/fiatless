-- Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_supported_issuer.
-- Without it: an admitted asset could be left naming an issuer the policy no longer approves.
CREATE TRIGGER xrpl_supported_issuers_protected BEFORE DELETE OR UPDATE ON public.xrpl_supported_issuers FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_supported_issuer();
COMMENT ON TRIGGER xrpl_supported_issuers_protected ON public.xrpl_supported_issuers IS
    'Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it. '
    'Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_supported_issuer. Without '
    'it: an admitted asset could be left naming an issuer the policy no longer approves.';
