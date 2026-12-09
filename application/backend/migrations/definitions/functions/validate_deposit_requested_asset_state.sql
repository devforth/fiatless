-- Rule: a deposit wallet requests only an asset of its network that is active for deposits.
-- Mechanism: re-check only, before the insert.
-- Without it: a deposit could be credited in an asset the gateway does not accept there.
CREATE OR REPLACE FUNCTION public.validate_deposit_requested_asset_state() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    configured_state text;
    configured_deposit BOOLEAN;
BEGIN
    SELECT state, deposit_enabled
      INTO configured_state, configured_deposit
      FROM public.chain_assets
     WHERE id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'requested deposit asset does not belong to wallet blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_deposit THEN
        RAISE EXCEPTION 'requested deposit asset is not active for deposits'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_deposit_requested_asset_state() IS
    'Rule: a deposit wallet requests only an asset of its network that is active for deposits. Mechanism: re-check '
    'only, before the insert. Without it: a deposit could be credited in an asset the gateway does not accept '
    'there.';

REVOKE ALL ON FUNCTION public.validate_deposit_requested_asset_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_deposit_requested_asset_state() TO fiatless_runtime;

-- Rule: a deposit wallet requests only an asset of its network that is active for deposits.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_deposit_requested_asset_state.
-- Without it: a deposit could be credited in an asset the gateway does not accept there.
CREATE OR REPLACE TRIGGER deposit_wallet_requested_assets_validate_state BEFORE INSERT ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_requested_asset_state();
COMMENT ON TRIGGER deposit_wallet_requested_assets_validate_state ON public.deposit_wallet_requested_assets IS
    'Rule: a deposit wallet requests only an asset of its network that is active for deposits. Mechanism: re-check '
    'only: BEFORE INSERT row trigger running validate_deposit_requested_asset_state. Without it: a deposit could be'
    ' credited in an asset the gateway does not accept there.';
