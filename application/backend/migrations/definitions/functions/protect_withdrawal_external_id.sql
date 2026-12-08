-- Rule: a payout keeps its merchant reference.
-- Mechanism: re-check only, before the update.
-- Without it: a merchant's retry could match another payout.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_external_id() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'withdrawal command identity is immutable'
        USING ERRCODE = '55000';
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_external_id() IS
    'Rule: a payout keeps its merchant reference. Mechanism: re-check only, before the update. Without it: a '
    'merchant''s retry could match another payout.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_external_id() FROM PUBLIC;
