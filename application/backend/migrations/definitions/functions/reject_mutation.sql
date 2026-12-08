-- Rule: rows of an append-only table never change or go; the trigger names the refusal.
-- Mechanism: reject, before the update or delete, with the message its trigger passes.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE FUNCTION public.reject_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION '%', TG_ARGV[0]
        USING ERRCODE = '55000';
END;
$$;

COMMENT ON FUNCTION public.reject_mutation() IS
    'Rule: rows of an append-only table never change or go; the trigger names the refusal. Mechanism: reject, '
    'before the update or delete, with the message its trigger passes. Without it: evidence the gateway keeps, such'
    ' as postings, intents and audit events, could be rewritten.';

REVOKE ALL ON FUNCTION public.reject_mutation() FROM PUBLIC;
