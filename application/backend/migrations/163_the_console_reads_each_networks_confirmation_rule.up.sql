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

-- The console's catalog: each network's active confirmation rule (its count or phase), read beside the head it already
-- reads, never from the merchant API. The backend stays the only writer.
GRANT SELECT ON TABLE public.confirmation_policies TO fiatless_admin;

COMMIT;
