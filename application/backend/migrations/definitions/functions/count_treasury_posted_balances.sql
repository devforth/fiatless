-- Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root it
--   reverses, and no gap credit.
-- Mechanism: kept total, per statement on ledger_postings. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the treasury's posted balance, which the custody check compares with the chain, would drift.
CREATE OR REPLACE FUNCTION public.count_treasury_posted_balances() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT root.blockchain_id, root.chain_asset_id,
           sum(CASE inserted.direction WHEN 'credit' THEN inserted.amount ELSE -inserted.amount END)
      FROM inserted
     -- A root is its own; only a reversal walks up its chain.
     CROSS JOIN LATERAL (
           SELECT root.id, root.blockchain_id, root.chain_asset_id, root.source_type, root.chain_effect_id
             FROM public.ledger_postings AS root
            WHERE root.id = CASE WHEN inserted.reverses_posting_id IS NULL THEN inserted.id
                                 ELSE public.posting_root(inserted.reverses_posting_id) END
           OFFSET 0) AS root
     WHERE public.treasury_takes_root(root.source_type, root.chain_effect_id)
       AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
     GROUP BY 1, 2
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_treasury_posted_balances() IS
    'Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root '
    'it reverses, and no gap credit. Mechanism: kept total, per statement on ledger_postings. It runs with JIT and '
    'sequential scans off (definitions/README.md, Planner settings). Without it: the treasury''s posted balance, '
    'which the custody check compares with the chain, would drift.';

REVOKE ALL ON FUNCTION public.count_treasury_posted_balances() FROM PUBLIC;

-- Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root it
--   reverses, and no gap credit.
-- Mechanism: kept total: AFTER INSERT statement trigger running count_treasury_posted_balances.
-- Without it: the treasury's posted balance, which the custody check compares with the chain, would drift.
CREATE OR REPLACE TRIGGER ledger_postings_treasury_balance AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.count_treasury_posted_balances();
COMMENT ON TRIGGER ledger_postings_treasury_balance ON public.ledger_postings IS
    'Rule: treasury_posted_balances counts each new posting whose root the treasury takes, a reversal by the root '
    'it reverses, and no gap credit. Mechanism: kept total: AFTER INSERT statement trigger running '
    'count_treasury_posted_balances. Without it: the treasury''s posted balance, which the custody check compares '
    'with the chain, would drift.';
