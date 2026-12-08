-- Rule: answers the database's system identifier and WAL timeline, or nothing where the role may not read them.
-- Mechanism: read only: a helper the restore check calls.
-- Without it: a restored copy could not be told from the database it was taken from.
CREATE OR REPLACE FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint) RETURNS record
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    SELECT control.system_identifier::text,
           ('x' || substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8))::bit(32)::bigint
      INTO system_identifier, timeline
      FROM pg_control_system() AS control;
EXCEPTION WHEN OTHERS THEN
    system_identifier := NULL;
    timeline := NULL;
END;
$$;

COMMENT ON FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint) IS
    'Rule: answers the database''s system identifier and WAL timeline, or nothing where the role may not read them.'
    ' Mechanism: read only: a helper the restore check calls. Without it: a restored copy could not be told from '
    'the database it was taken from.';

REVOKE ALL ON FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint) TO fiatless_runtime;
