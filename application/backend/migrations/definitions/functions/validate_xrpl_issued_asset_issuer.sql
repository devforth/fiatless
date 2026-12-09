-- Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an
--   issuer approved on its network.
-- Mechanism: re-check only, before the insert.
-- Without it: the gateway could hold, or pay out, an unapproved issuer's paper.
CREATE OR REPLACE FUNCTION public.validate_xrpl_issued_asset_issuer() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    claimed_currency TEXT;
    claimed_issuer TEXT;
BEGIN
    IF NEW.standard <> 'xrpl_issued' THEN
        RETURN NEW;
    END IF;
    IF NEW.amount_model <> 'xrpl_decimal' OR NEW.decimals IS NOT NULL THEN
        -- An issued currency carried on a fixed scale would truncate every
        -- balance it holds to that scale. It has none: the value is a decimal
        -- with an exponent, and ck_chain_assets_amount_model already pairs the
        -- model with a NULL decimals. Saying it HERE names the asset standard
        -- that got it wrong instead of a constraint three layers down.
        RAISE EXCEPTION
            'XRPL issued asset % must use amount_model xrpl_decimal with no decimals', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    claimed_currency := NEW.identity ->> 'currency';
    claimed_issuer := NEW.identity ->> 'issuer';
    IF claimed_currency IS NULL OR claimed_issuer IS NULL THEN
        RAISE EXCEPTION
            'XRPL issued asset % must name both a currency and an issuer', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    -- The key IS the pair. Comparing them here is what stops an identity saying
    -- one issuer while the key -- which every runtime binding is derived from --
    -- says another.
    IF NEW.asset_key IS DISTINCT FROM 'xrpl:' || claimed_currency || ':' || claimed_issuer THEN
        RAISE EXCEPTION
            'XRPL issued asset key % does not spell its own (currency, issuer) identity', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    IF NOT EXISTS (
        SELECT 1
          FROM public.xrpl_supported_issuers AS policy
         WHERE policy.blockchain_id = NEW.blockchain_id
           AND policy.issuer_address = claimed_issuer
    ) THEN
        RAISE EXCEPTION
            'XRPL issuer % is not approved on this network; approve it before admitting %',
            claimed_issuer, NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_xrpl_issued_asset_issuer() IS
    'Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an '
    'issuer approved on its network. Mechanism: re-check only, before the insert. Without it: the gateway could '
    'hold, or pay out, an unapproved issuer''s paper.';

SET default_tablespace = '';

SET default_table_access_method = heap;

REVOKE ALL ON FUNCTION public.validate_xrpl_issued_asset_issuer() FROM PUBLIC;

-- Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an
--   issuer approved on its network.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_xrpl_issued_asset_issuer.
-- Without it: the gateway could hold, or pay out, an unapproved issuer's paper.
CREATE OR REPLACE TRIGGER chain_assets_xrpl_issuer_is_approved BEFORE INSERT ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.validate_xrpl_issued_asset_issuer();
COMMENT ON TRIGGER chain_assets_xrpl_issuer_is_approved ON public.chain_assets IS
    'Rule: an XRPL issued asset uses the decimal model, spells its key from its currency and issuer, and names an '
    'issuer approved on its network. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_xrpl_issued_asset_issuer. Without it: the gateway could hold, or pay out, an unapproved issuer''s '
    'paper.';
