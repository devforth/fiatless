-- Rule: answers whether a point-in-time recovery is open: an unaccepted hold, or a database whose identity differs
--   from the one recorded.
-- Mechanism: read only: a helper the claim checks call.
-- Without it: a restored database would start sending before anyone checked what the lost one sent.
CREATE OR REPLACE FUNCTION public.recovery_hold_open() RETURNS boolean
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (SELECT 1 FROM public.recovery_holds WHERE accepted_at IS NULL)
        OR EXISTS (
            SELECT 1
              FROM public.database_identities AS recorded
             CROSS JOIN public.database_identity_now() AS current_identity
             WHERE current_identity.system_identifier IS NOT NULL
               AND (recorded.system_identifier, recorded.timeline)
                   IS DISTINCT FROM (current_identity.system_identifier, current_identity.timeline))
$$;

COMMENT ON FUNCTION public.recovery_hold_open() IS
    'Rule: answers whether a point-in-time recovery is open: an unaccepted hold, or a database whose identity '
    'differs from the one recorded. Mechanism: read only: a helper the claim checks call. Without it: a restored '
    'database would start sending before anyone checked what the lost one sent.';

REVOKE ALL ON FUNCTION public.recovery_hold_open() FROM PUBLIC;
GRANT ALL ON FUNCTION public.recovery_hold_open() TO fiatless_runtime;
