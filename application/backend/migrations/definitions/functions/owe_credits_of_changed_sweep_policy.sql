-- Rule: unswept_deposit_credits follows a change to a network's sweep policy.
-- Mechanism: kept total, per row on chain_sweep_policies. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: credits would wait, or be swept, by a policy that no longer holds.
CREATE OR REPLACE FUNCTION public.owe_credits_of_changed_sweep_policy() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_asset_id = OLD.chain_asset_id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        -- The week's credits by their index, the asset outside: inside, stale statistics read the asset's history.
        PERFORM public.refresh_unswept_deposit_credits(ARRAY(
            SELECT credit.id
              FROM (SELECT credit.id, credit.chain_asset_id FROM public.chain_effects AS credit
                     WHERE credit.created_at > now() - interval '7 days' AND credit.wallet_id IS NOT NULL
                       AND credit.kind = 'balance_delta' AND credit.amount > 0
                    OFFSET 0) AS credit
             WHERE credit.chain_asset_id = NEW.chain_asset_id));
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_credits_of_changed_sweep_policy() IS
    'Rule: unswept_deposit_credits follows a change to a network''s sweep policy. Mechanism: kept total, per row on'
    ' chain_sweep_policies. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: credits would wait, or be swept, by a policy that no longer holds.';

REVOKE ALL ON FUNCTION public.owe_credits_of_changed_sweep_policy() FROM PUBLIC;
