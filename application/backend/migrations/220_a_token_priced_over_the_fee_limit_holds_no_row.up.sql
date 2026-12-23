BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 220 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A Tron token priced above the fee limit is held by its lane's own price check, and its payouts name the wait
-- (withdrawals.last_error), as Bitcoin's do. No other object reads the table.
DROP TABLE public.outbound_fee_limit_holds;

COMMIT;
