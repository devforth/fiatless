-- Rule: unswept_deposit_credits drops the credits of deleted effects.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a deleted credit would still read as waiting to be swept.
CREATE OR REPLACE FUNCTION public.forget_deleted_deposit_credits() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit
     WHERE credit.chain_effect_id IN (SELECT deleted.id FROM deleted);
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_deleted_deposit_credits() IS
    'Rule: unswept_deposit_credits drops the credits of deleted effects. Mechanism: kept total, per statement on '
    'chain_effects. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without '
    'it: a deleted credit would still read as waiting to be swept.';

REVOKE ALL ON FUNCTION public.forget_deleted_deposit_credits() FROM PUBLIC;

-- Rule: unswept_deposit_credits drops the credits of deleted effects.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_deleted_deposit_credits.
-- Without it: a deleted credit would still read as waiting to be swept.
CREATE OR REPLACE TRIGGER chain_effects_forget_deposit_credits AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_deleted_deposit_credits();
COMMENT ON TRIGGER chain_effects_forget_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits drops the credits of deleted effects. Mechanism: kept total: AFTER DELETE '
    'statement trigger running forget_deleted_deposit_credits. Without it: a deleted credit would still read as '
    'waiting to be swept.';
