-- Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is
--   taken back.
-- Mechanism: kept total, per row on deposit_gap_incidents. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: the treasury's posted total would count a gap credit as treasury money.
CREATE OR REPLACE FUNCTION public.uncount_credited_deposit_gap() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT sums.blockchain_id, sums.chain_asset_id, sum(change.sign * sums.posted)
      FROM (SELECT NEW.posting_id AS id, -1 AS sign WHERE NEW.posting_id IS NOT NULL
            UNION ALL
            SELECT OLD.posting_id, 1 WHERE OLD.posting_id IS NOT NULL) AS change
     CROSS JOIN LATERAL (
           WITH RECURSIVE chain AS (
               SELECT root.blockchain_id, root.chain_asset_id, root.id, root.direction, root.amount
                 FROM public.ledger_postings AS root
                WHERE root.id = change.id AND root.reverses_posting_id IS NULL
                  AND public.treasury_takes_root(root.source_type, root.chain_effect_id)
               UNION ALL
               SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
                 FROM chain JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
           )
           SELECT chain.blockchain_id, chain.chain_asset_id,
                  sum(CASE chain.direction WHEN 'credit' THEN chain.amount ELSE -chain.amount END) AS posted
             FROM chain
            GROUP BY 1, 2) AS sums
     GROUP BY 1, 2
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.uncount_credited_deposit_gap() IS
    'Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is'
    ' taken back. Mechanism: kept total, per row on deposit_gap_incidents. It runs with JIT and sequential scans '
    'off (definitions/README.md, Planner settings). Without it: the treasury''s posted total would count a gap '
    'credit as treasury money.';

REVOKE ALL ON FUNCTION public.uncount_credited_deposit_gap() FROM PUBLIC;

-- Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is
--   taken back.
-- Mechanism: kept total: AFTER UPDATE OF posting_id row trigger, when ((old.posting_id IS DISTINCT FROM
--   new.posting_id)), running uncount_credited_deposit_gap.
-- Without it: the treasury's posted total would count a gap credit as treasury money.
CREATE OR REPLACE TRIGGER deposit_gap_incidents_uncount_treasury AFTER UPDATE OF posting_id ON public.deposit_gap_incidents FOR EACH ROW WHEN ((old.posting_id IS DISTINCT FROM new.posting_id)) EXECUTE FUNCTION public.uncount_credited_deposit_gap();
COMMENT ON TRIGGER deposit_gap_incidents_uncount_treasury ON public.deposit_gap_incidents IS
    'Rule: a deposit gap credited from treasury funds leaves treasury_posted_balances, and returns if the credit is'
    ' taken back. Mechanism: kept total: AFTER UPDATE OF posting_id row trigger, when ((old.posting_id IS DISTINCT '
    'FROM new.posting_id)), running uncount_credited_deposit_gap. Without it: the treasury''s posted total would '
    'count a gap credit as treasury money.';
