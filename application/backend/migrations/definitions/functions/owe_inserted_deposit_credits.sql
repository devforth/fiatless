-- Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a deposit would never be offered to the sweep planner.
CREATE OR REPLACE FUNCTION public.owe_inserted_deposit_credits() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(credit.id) INTO owed
      FROM inserted AS credit
     WHERE credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0;
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_inserted_deposit_credits() IS
    'Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet. Mechanism: kept '
    'total, per statement on chain_effects. It runs with JIT and sequential scans off (definitions/README.md, '
    'Planner settings). Without it: a deposit would never be offered to the sweep planner.';

REVOKE ALL ON FUNCTION public.owe_inserted_deposit_credits() FROM PUBLIC;

-- Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet.
-- Mechanism: kept total: AFTER INSERT statement trigger running owe_inserted_deposit_credits.
-- Without it: a deposit would never be offered to the sweep planner.
CREATE OR REPLACE TRIGGER chain_effects_owe_deposit_credits AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.owe_inserted_deposit_credits();
COMMENT ON TRIGGER chain_effects_owe_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits counts each new positive balance effect at a customer wallet. Mechanism: kept '
    'total: AFTER INSERT statement trigger running owe_inserted_deposit_credits. Without it: a deposit would never '
    'be offered to the sweep planner.';
