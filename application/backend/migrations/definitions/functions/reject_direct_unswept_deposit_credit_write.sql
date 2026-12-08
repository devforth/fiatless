-- Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows.
-- Mechanism: reject, unless the write comes from its kept-total triggers. It runs with JIT off
--   (definitions/README.md, Planner settings).
-- Without it: a hand edit could make the sweep planner skip or repeat a deposit.
CREATE OR REPLACE FUNCTION public.reject_direct_unswept_deposit_credit_write() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'an unswept deposit credit is written only by the credits, sweeps and policies it follows'
            USING ERRCODE = '55000';
    END IF;
    RETURN CASE TG_OP WHEN 'DELETE' THEN OLD ELSE NEW END;
END;
$$;

COMMENT ON FUNCTION public.reject_direct_unswept_deposit_credit_write() IS
    'Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows. Mechanism: '
    'reject, unless the write comes from its kept-total triggers. It runs with JIT off (definitions/README.md, '
    'Planner settings). Without it: a hand edit could make the sweep planner skip or repeat a deposit.';

REVOKE ALL ON FUNCTION public.reject_direct_unswept_deposit_credit_write() FROM PUBLIC;
