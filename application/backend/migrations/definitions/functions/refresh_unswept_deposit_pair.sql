-- Rule: rebuilds the unswept credits of one deposit wallet and asset.
-- Mechanism: kept total: the refresh the deposit triggers call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a deposit wallet's credits would follow its old state.
CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_pair(deposit uuid, asset uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit
     WHERE credit.deposit_wallet_id = deposit AND credit.chain_asset_id = asset;
    -- The wallet's credits by its key alone: ANDed with the asset or the week, stale statistics read the asset's history.
    PERFORM public.refresh_unswept_deposit_credits(ARRAY(
        SELECT credit.id
          FROM public.deposit_wallets AS wallet
         CROSS JOIN LATERAL (
               SELECT credit.id, credit.chain_asset_id, credit.created_at
                 FROM public.chain_effects AS credit WHERE credit.wallet_id = wallet.wallet_id
               OFFSET 0) AS credit
         WHERE wallet.id = deposit AND credit.chain_asset_id = asset AND credit.created_at > now() - interval '7 days'));
END;
$$;

COMMENT ON FUNCTION public.refresh_unswept_deposit_pair(deposit uuid, asset uuid) IS
    'Rule: rebuilds the unswept credits of one deposit wallet and asset. Mechanism: kept total: the refresh the '
    'deposit triggers call. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). '
    'Without it: a deposit wallet''s credits would follow its old state.';

REVOKE ALL ON FUNCTION public.refresh_unswept_deposit_pair(deposit uuid, asset uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.refresh_unswept_deposit_pair(deposit uuid, asset uuid) TO fiatless_runtime;
