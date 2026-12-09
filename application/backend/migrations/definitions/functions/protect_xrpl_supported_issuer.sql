-- Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it.
-- Mechanism: re-check only, before the update or delete.
-- Without it: an admitted asset could be left naming an issuer the policy no longer approves.
CREATE OR REPLACE FUNCTION public.protect_xrpl_supported_issuer() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    dependents BIGINT;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'an XRPL issuer approval is immutable; withdraw it and approve again'
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO dependents
      FROM public.chain_assets AS asset
     WHERE asset.blockchain_id = OLD.blockchain_id
       AND asset.standard = 'xrpl_issued'
       AND asset.identity ->> 'issuer' = OLD.issuer_address;
    IF dependents > 0 THEN
        -- chain_assets rows cannot be deleted, so this would leave an admitted,
        -- decodable asset whose issuer the policy no longer names -- a state no
        -- later check could distinguish from one that was never approved.
        RAISE EXCEPTION
            'cannot withdraw XRPL issuer %: % admitted asset(s) name it',
            OLD.issuer_address, dependents
            USING ERRCODE = '55000';
    END IF;
    RETURN OLD;
END;
$$;

COMMENT ON FUNCTION public.protect_xrpl_supported_issuer() IS
    'Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it. '
    'Mechanism: re-check only, before the update or delete. Without it: an admitted asset could be left naming an '
    'issuer the policy no longer approves.';

REVOKE ALL ON FUNCTION public.protect_xrpl_supported_issuer() FROM PUBLIC;

-- Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_supported_issuer.
-- Without it: an admitted asset could be left naming an issuer the policy no longer approves.
CREATE OR REPLACE TRIGGER xrpl_supported_issuers_protected BEFORE DELETE OR UPDATE ON public.xrpl_supported_issuers FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_supported_issuer();
COMMENT ON TRIGGER xrpl_supported_issuers_protected ON public.xrpl_supported_issuers IS
    'Rule: an XRPL issuer approval never changes, and is withdrawn only while no admitted asset names it. '
    'Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_xrpl_supported_issuer. Without '
    'it: an admitted asset could be left naming an issuer the policy no longer approves.';
