-- Rule: rebuilds the unswept credits of the given effects: a confirmed deposit credit the wallet's later sweeps
--   have not taken, under its network's policy.
-- Mechanism: kept total: the refresh the credit triggers call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the sweep planner would miss deposits or sweep them twice.
CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     -- By its id alone: beside its other conditions, a plan made while the table was small read the deposit credits'
     -- partial index, every credit of a payment once per credit.
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.kind, credit.amount, credit.created_at
             FROM public.chain_effects AS credit WHERE credit.id = owed.id
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
       AND event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy
                    WHERE policy.chain_asset_id = credit.chain_asset_id AND policy.enabled)
       -- The wallet's sweeps after the credit by their index alone: as an anti-join, a plan sized for thousands of
       -- credits read every sweep of every wallet once per credit.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT sweep.status FROM public.withdrawals AS sweep
                    WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                      AND sweep.kind = 'sweep' AND sweep.created_at > chain_tx.confirmed_at
                   OFFSET 0) AS sweep
            WHERE sweep.status = 'confirmed')
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$$;

COMMENT ON FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) IS
    'Rule: rebuilds the unswept credits of the given effects: a confirmed deposit credit the wallet''s later sweeps'
    ' have not taken, under its network''s policy. Mechanism: kept total: the refresh the credit triggers call. It '
    'runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: the sweep '
    'planner would miss deposits or sweep them twice.';

REVOKE ALL ON FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[]) TO fiatless_runtime;
