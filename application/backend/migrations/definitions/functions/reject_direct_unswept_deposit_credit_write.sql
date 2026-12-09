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

-- Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows.
-- Mechanism: reject: BEFORE INSERT or DELETE or UPDATE row trigger running
--   reject_direct_unswept_deposit_credit_write.
-- Without it: a hand edit could make the sweep planner skip or repeat a deposit.
CREATE OR REPLACE TRIGGER unswept_deposit_credits_follow_credits BEFORE INSERT OR DELETE OR UPDATE ON public.unswept_deposit_credits FOR EACH ROW EXECUTE FUNCTION public.reject_direct_unswept_deposit_credit_write();
COMMENT ON TRIGGER unswept_deposit_credits_follow_credits ON public.unswept_deposit_credits IS
    'Rule: unswept_deposit_credits is written only by the credits, sweeps and policies it follows. Mechanism: '
    'reject: BEFORE INSERT or DELETE or UPDATE row trigger running reject_direct_unswept_deposit_credit_write. '
    'Without it: a hand edit could make the sweep planner skip or repeat a deposit.';
