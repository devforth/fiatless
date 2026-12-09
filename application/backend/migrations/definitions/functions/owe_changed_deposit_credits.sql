-- Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes.
-- Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the sweep planner would sweep a credit that moved, or miss one that arrived.
CREATE OR REPLACE FUNCTION public.owe_changed_deposit_credits() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(DISTINCT changed.id) INTO owed
      FROM (SELECT version.id
              FROM (SELECT credit.id, credit.wallet_id, credit.kind, credit.amount, credit.event_id,
                           credit.chain_asset_id, credit.blockchain_id, credit.created_at, 1 AS sign
                      FROM new_effects AS credit
                    UNION ALL
                    SELECT credit.id, credit.wallet_id, credit.kind, credit.amount, credit.event_id,
                           credit.chain_asset_id, credit.blockchain_id, credit.created_at, -1
                      FROM old_effects AS credit) AS version
             GROUP BY version.id, version.wallet_id, version.kind, version.amount, version.event_id,
                      version.chain_asset_id, version.blockchain_id, version.created_at
            HAVING sum(version.sign) <> 0) AS changed;
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_changed_deposit_credits() IS
    'Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes. '
    'Mechanism: kept total, per statement on chain_effects. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: the sweep planner would sweep a credit that moved, or '
    'miss one that arrived.';

REVOKE ALL ON FUNCTION public.owe_changed_deposit_credits() FROM PUBLIC;

-- Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes.
-- Mechanism: kept total: AFTER UPDATE statement trigger running owe_changed_deposit_credits.
-- Without it: the sweep planner would sweep a credit that moved, or miss one that arrived.
CREATE OR REPLACE TRIGGER chain_effects_owe_changed_deposit_credits AFTER UPDATE ON public.chain_effects REFERENCING OLD TABLE AS old_effects NEW TABLE AS new_effects FOR EACH STATEMENT EXECUTE FUNCTION public.owe_changed_deposit_credits();
COMMENT ON TRIGGER chain_effects_owe_changed_deposit_credits ON public.chain_effects IS
    'Rule: unswept_deposit_credits follows each credit effect whose wallet, amount, asset or event changes. '
    'Mechanism: kept total: AFTER UPDATE statement trigger running owe_changed_deposit_credits. Without it: the '
    'sweep planner would sweep a credit that moved, or miss one that arrived.';
