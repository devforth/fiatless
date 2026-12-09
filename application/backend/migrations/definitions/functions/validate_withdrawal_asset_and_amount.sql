-- Rule: a payout's asset belongs to its network and is enabled for its kind (payouts and top-ups by the treasury,
--   sweeps by their policy), and its amount is exact in the asset's precision.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be accepted in an asset or amount the chain cannot carry.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    configured_model text;
    configured_decimals INTEGER;
    configured_state text;
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           asset.state,
           -- A sweep moves an asset its enabled policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN EXISTS (
                    SELECT 1 FROM public.chain_sweep_policies AS policy
                     WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                       AND policy.enabled)
                ELSE asset.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
           configured_state,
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

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.amount::text, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.amount::text, '.') > 0 THEN split_part(NEW.amount::text, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;

        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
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
