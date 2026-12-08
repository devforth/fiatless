-- Rule: a gas top-up commits only together with the sweep that waits on it.
-- Mechanism: re-check only, deferred to commit, raising the constraint name gas_top_up_commits_with_its_sweep.
-- Without it: the treasury could pay gas to an address no sweep then empties.
CREATE OR REPLACE FUNCTION public.assert_gas_top_up_has_its_sweep() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawals AS sweep
         WHERE sweep.after_withdrawal_id = NEW.id
           AND sweep.blockchain_id = NEW.blockchain_id
           AND sweep.kind = 'sweep') THEN
        RAISE EXCEPTION 'gas top-up % commits only with the sweep that waits on it', NEW.id
            USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_commits_with_its_sweep';
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.assert_gas_top_up_has_its_sweep() IS
    'Rule: a gas top-up commits only together with the sweep that waits on it. Mechanism: re-check only, deferred '
    'to commit, raising the constraint name gas_top_up_commits_with_its_sweep. Without it: the treasury could pay '
    'gas to an address no sweep then empties.';

REVOKE ALL ON FUNCTION public.assert_gas_top_up_has_its_sweep() FROM PUBLIC;
