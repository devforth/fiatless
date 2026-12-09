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

-- Rule: a payout keeps its merchant reference.
-- Mechanism: re-check only: BEFORE UPDATE OF external_id row trigger, when (((new.external_id)::text IS DISTINCT
--   FROM (old.external_id)::text)), running protect_withdrawal_external_id.
-- Without it: a merchant's retry could match another payout.
CREATE OR REPLACE TRIGGER withdrawals_external_id_guard BEFORE UPDATE OF external_id ON public.withdrawals FOR EACH ROW WHEN (((new.external_id)::text IS DISTINCT FROM (old.external_id)::text)) EXECUTE FUNCTION public.protect_withdrawal_external_id();
COMMENT ON TRIGGER withdrawals_external_id_guard ON public.withdrawals IS
    'Rule: a payout keeps its merchant reference. Mechanism: re-check only: BEFORE UPDATE OF external_id row '
    'trigger, when (((new.external_id)::text IS DISTINCT FROM (old.external_id)::text)), running '
    'protect_withdrawal_external_id. Without it: a merchant''s retry could match another payout.';
