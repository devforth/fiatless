BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The payment door looks up the deposit wallet at each address a payment paid: by the address as stored, and on
-- eip155 by the lowercase spelling EVM effects carry, as idx_wallets_address and idx_wallets_lower_address serve wallets.
CREATE INDEX idx_deposit_wallets_address ON public.deposit_wallets (address);
CREATE INDEX idx_deposit_wallets_lower_address ON public.deposit_wallets (lower(address));

COMMIT;
