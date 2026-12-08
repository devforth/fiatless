-- Rule: an XRPL account reserve observation is never deleted and never moves back to an older ledger.
-- Mechanism: re-check only, before the update or delete.
-- Without it: an older reserve could replace a newer one and let a payout spend the reserve.
CREATE OR REPLACE FUNCTION public.protect_xrpl_account_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'XRPL account reserve observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.observed_ledger < OLD.observed_ledger THEN
        RAISE EXCEPTION
            'XRPL account % reserve observation moves backwards from ledger % to %',
            OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_xrpl_account_reserve() IS
    'Rule: an XRPL account reserve observation is never deleted and never moves back to an older ledger. Mechanism:'
    ' re-check only, before the update or delete. Without it: an older reserve could replace a newer one and let a '
    'payout spend the reserve.';

REVOKE ALL ON FUNCTION public.protect_xrpl_account_reserve() FROM PUBLIC;
