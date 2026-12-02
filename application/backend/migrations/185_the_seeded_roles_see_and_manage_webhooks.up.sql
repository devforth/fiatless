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

-- The console seeds only missing roles, so an install's seeded operator and merchant take the Webhooks pages' keys here,
-- and its observer the one that reads them. A role an administrator created or saved is theirs, and an empty one is the
-- console's to fill at its start. Sorted as the console stores grants (validateGrants: JavaScript's order, the C
-- collation's).
UPDATE public.admin_roles AS role
   SET permissions = (SELECT jsonb_agg(granted.key ORDER BY granted.key COLLATE "C")
                        FROM (SELECT DISTINCT held.key
                                FROM jsonb_array_elements_text(role.permissions || seeded.keys) AS held(key)) AS granted)
  FROM (VALUES ('operator', '["custom:webhooks.manage", "custom:webhooks.read"]'::jsonb),
               ('merchant', '["custom:webhooks.manage", "custom:webhooks.read"]'::jsonb),
               ('observer', '["custom:webhooks.read"]'::jsonb)) AS seeded(name, keys)
 WHERE role.name = seeded.name
   AND jsonb_array_length(role.permissions) > 0
   AND NOT role.permissions @> seeded.keys
   AND NOT EXISTS (
       SELECT 1 FROM public.audit_events AS event
        WHERE event.target_type = 'admin_role' AND event.target_id = role.name
          AND event.action IN ('admin_console.admin_roles.create', 'admin_console.admin_roles.edit'));

COMMIT;
