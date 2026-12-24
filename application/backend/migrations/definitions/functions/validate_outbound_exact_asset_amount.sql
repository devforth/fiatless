-- Rule: an outbound amount is positive, of an asset of its network, and exact in that asset's precision.
-- Mechanism: read only: a helper the posting and payout checks call.
-- Without it: a payout could ask the chain for an amount it cannot carry exactly, and settle a different one.
CREATE OR REPLACE FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    configured_model text;
    configured_decimals INTEGER;
BEGIN
    SELECT amount_model, decimals
      INTO configured_model, configured_decimals
      FROM public.chain_assets
     WHERE id = checked_chain_asset_id
       AND blockchain_id = checked_blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'outbound amount asset does not belong to network'
            USING ERRCODE = '23503';
    END IF;
    IF checked_amount <= 0 THEN
        RAISE EXCEPTION 'outbound amount must be positive'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(checked_amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM checked_amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'outbound amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported outbound amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric) IS
    'Rule: an outbound amount is positive, of an asset of its network, and exact in that asset''s precision. '
    'Mechanism: read only: a helper the posting and payout checks call. Without it: a payout could ask the chain '
    'for an amount it cannot carry exactly, and settle a different one.';

REVOKE ALL ON FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric) TO fiatless_runtime;
