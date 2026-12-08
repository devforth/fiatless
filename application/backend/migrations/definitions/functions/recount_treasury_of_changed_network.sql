-- Rule: a network whose runtime identity or treasury binding changes recounts its treasury's posted totals.
-- Mechanism: kept total, per row. It runs with JIT off (definitions/README.md, Planner settings).
-- Without it: the treasury's posted balance would follow the old treasury address.
CREATE OR REPLACE FUNCTION public.recount_treasury_of_changed_network() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM public.recount_treasury_posted_balances(OLD.blockchain_id);
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id) THEN
        PERFORM public.recount_treasury_posted_balances(NEW.blockchain_id);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.recount_treasury_of_changed_network() IS
    'Rule: a network whose runtime identity or treasury binding changes recounts its treasury''s posted totals. '
    'Mechanism: kept total, per row. It runs with JIT off (definitions/README.md, Planner settings). Without it: '
    'the treasury''s posted balance would follow the old treasury address.';

REVOKE ALL ON FUNCTION public.recount_treasury_of_changed_network() FROM PUBLIC;
