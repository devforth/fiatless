-- Rule: a payout's asset belongs to its network and is enabled for its kind (payouts and top-ups by the treasury,
--   sweeps by their policy), and its amount is exact in the asset's precision.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be accepted in an asset or amount the chain cannot carry.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    configured_state text;
    configured_withdraw BOOLEAN;
BEGIN
    SELECT asset.state,
           -- A sweep moves an asset its enabled policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN EXISTS (
                    SELECT 1 FROM public.chain_sweep_policies AS policy
                     WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                       AND policy.enabled)
                ELSE asset.withdraw_enabled END
      INTO configured_state,
           configured_withdraw
      FROM public.chain_assets asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;
    PERFORM public.validate_outbound_exact_asset_amount(NEW.chain_asset_id, NEW.blockchain_id, NEW.amount);
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_asset_and_amount() IS
    'Rule: a payout''s asset belongs to its network and is enabled for its kind (payouts and top-ups by the '
    'treasury, sweeps by their policy), and its amount is exact in the asset''s precision. Mechanism: re-check '
    'only, before the insert. Without it: a payout could be accepted in an asset or amount the chain cannot carry.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_asset_and_amount() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_asset_and_amount() TO fiatless_runtime;

-- Rule: a payout's asset belongs to its network and is enabled for its kind (payouts and top-ups by the treasury,
--   sweeps by their policy), and its amount is exact in the asset's precision.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_withdrawal_asset_and_amount.
-- Without it: a payout could be accepted in an asset or amount the chain cannot carry.
CREATE OR REPLACE TRIGGER withdrawals_asset_amount_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_asset_and_amount();
COMMENT ON TRIGGER withdrawals_asset_amount_guard ON public.withdrawals IS
    'Rule: a payout''s asset belongs to its network and is enabled for its kind (payouts and top-ups by the '
    'treasury, sweeps by their policy), and its amount is exact in the asset''s precision. Mechanism: re-check '
    'only: BEFORE INSERT row trigger running validate_withdrawal_asset_and_amount. Without it: a payout could be '
    'accepted in an asset or amount the chain cannot carry.';
