BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 234 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The console has these permissions no more. A saved role that still holds one grants nothing by it, yet a person whose
-- own role lacks the key may not change that role or put an account in it, and nobody can be given the key any more.
UPDATE public.admin_roles AS saved
   SET permissions = saved.permissions - gone.keys
  FROM (SELECT ARRAY[
           'custom:unrequested_arrivals.decide',
           'outbound_canonical_reorg_cases:filter',
           'outbound_canonical_reorg_cases:list',
           'outbound_canonical_reorg_cases:show'
       ] AS keys) AS gone
 WHERE saved.permissions ?| gone.keys;

COMMIT;
