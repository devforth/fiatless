-- Rule: a change to a row the console shows live is announced on its topic, with no row data.
-- Mechanism: console: pg_notify on the table's channel with a bounded payload, so it cannot fail the money write it
--   runs inside.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE OR REPLACE FUNCTION public.notify_console_change() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- No row data, no dynamic SQL, a bounded payload: it runs inside money writes and must not fail them.
    PERFORM pg_catalog.pg_notify('console_changes',
        pg_catalog.json_build_object('t', COALESCE(TG_ARGV[0], TG_TABLE_NAME))::text);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.notify_console_change() IS
    'Rule: a change to a row the console shows live is announced on its topic, with no row data. Mechanism: '
    'console: pg_notify on the table''s channel with a bounded payload, so it cannot fail the money write it runs '
    'inside. Without it: the console would show stale payouts, balances and cases until reloaded.';

REVOKE ALL ON FUNCTION public.notify_console_change() FROM PUBLIC;
