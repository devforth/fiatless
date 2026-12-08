-- Rule: names why an XRPL trust line cannot carry an issued payment, or nothing when it can: no approved issuer, no
--   line, frozen, unauthorized, or no room in the limit.
-- Mechanism: read only: the refusal the XRPL intent check raises.
-- Without it: an operator would get one 'cannot pay' for six different repairs.
CREATE OR REPLACE FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) RETURNS text
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    line public.xrpl_trust_lines%ROWTYPE;
    -- NOT named issuer_address. plpgsql resolves an unqualified name to the
    -- VARIABLE before the column, so `policy.issuer_address = issuer_address`
    -- with a variable of that name is ambiguous and the function raises 42702
    -- at runtime -- on every call, having compiled and installed cleanly.
    asset_issuer TEXT;
    issuer_requires_auth BOOLEAN;
BEGIN
    IF direction NOT IN ('send', 'receive') THEN
        RAISE EXCEPTION 'unknown XRPL trust line direction %', direction
            USING ERRCODE = '23514';
    END IF;
    IF needed IS NULL OR needed <= 0 THEN
        RAISE EXCEPTION 'an XRPL trust line check needs a positive amount'
            USING ERRCODE = '23514';
    END IF;

    SELECT asset.identity ->> 'issuer' INTO asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = checked_chain_asset_id
       AND asset.blockchain_id = checked_blockchain_id
       AND asset.standard = 'xrpl_issued';
    IF NOT FOUND THEN
        RETURN 'asset_is_not_an_xrpl_issued_currency';
    END IF;

    SELECT policy.requires_authorization INTO issuer_requires_auth
      FROM public.xrpl_supported_issuers AS policy
     WHERE policy.blockchain_id = checked_blockchain_id
       AND policy.issuer_address = asset_issuer;
    IF NOT FOUND THEN
        -- The approval was withdrawn, or this row predates the policy. Either
        -- way the operator has not said they will hold this issuer's paper.
        RETURN 'issuer_is_not_approved';
    END IF;

    -- The issuer itself never needs a trust line to its own currency: it has no
    -- balance in the line, it IS the obligation. A payment sourced from the
    -- issuer creates the currency.
    IF checked_address = asset_issuer THEN
        RETURN NULL;
    END IF;

    SELECT * INTO line
      FROM public.xrpl_trust_lines AS trust
     WHERE trust.blockchain_id = checked_blockchain_id
       AND trust.account_address = checked_address
       AND trust.chain_asset_id = checked_chain_asset_id;
    IF NOT FOUND THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    -- A zero limit with a zero balance is how an observer writes down "the node
    -- answered and there is no line here" -- rippled deletes a trust line the
    -- moment both reach zero, so this IS the closed state. It gets the same name
    -- as no row at all, because the operator's fix is the same one: create the
    -- line. Leaving it to fall through would instead report "the limit leaves no
    -- room", which sends them to raise a limit on an object that does not exist.
    IF line.trust_limit = 0 AND line.balance = 0 THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    IF line.peer_frozen THEN
        RETURN 'trust_line_is_frozen_by_the_issuer';
    END IF;
    IF line.frozen THEN
        RETURN 'trust_line_is_frozen_by_this_deployment';
    END IF;
    IF issuer_requires_auth AND NOT line.authorized THEN
        RETURN 'holder_is_not_authorized_by_the_issuer';
    END IF;

    IF direction = 'send' THEN
        -- A holder pays only the issuer under its Global Freeze, and a transfer fee needs a SendMax we never sign.
        IF line.issuer_global_freeze THEN
            RETURN 'issuer_global_freeze';
        END IF;
        IF line.issuer_transfer_rate NOT IN (0, 1000000000) THEN
            RETURN 'issuer_transfer_fee_unsupported';
        END IF;
        IF line.balance < needed THEN
            RETURN 'trust_line_balance_is_insufficient';
        END IF;
    ELSE
        IF line.trust_limit - line.balance < needed THEN
            RETURN 'trust_line_limit_leaves_no_room';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) IS
    'Rule: names why an XRPL trust line cannot carry an issued payment, or nothing when it can: no approved issuer,'
    ' no line, frozen, unauthorized, or no room in the limit. Mechanism: read only: the refusal the XRPL intent '
    'check raises. Without it: an operator would get one ''cannot pay'' for six different repairs.';

REVOKE ALL ON FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) TO fiatless_runtime;
