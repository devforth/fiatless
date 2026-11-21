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

-- The console says why a held token's other payouts wait: its one hold row is all the lane writes for them.
GRANT SELECT ON public.outbound_fee_limit_holds TO fiatless_admin;

COMMIT;
