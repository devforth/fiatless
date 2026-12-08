-- Rule: answers the treasury's posted total per asset from the postings themselves: every root the treasury takes
--   and its reversals, no gap credit.
-- Mechanism: read only: the recount and the custody checks read it. It runs with JIT off (definitions/README.md,
--   Planner settings).
-- Without it: a recount would have nothing to rebuild the kept totals from.
CREATE OR REPLACE FUNCTION public.treasury_posted_sums(network uuid) RETURNS TABLE(blockchain_id uuid, chain_asset_id uuid, posted numeric)
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    AS $$
    WITH RECURSIVE roots AS (
        SELECT root.id, root.blockchain_id, root.chain_asset_id
          FROM public.ledger_postings AS root
         WHERE (network IS NULL OR root.blockchain_id = network) AND root.reverses_posting_id IS NULL
           AND public.treasury_takes_root(root.source_type, root.chain_effect_id)
           AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
    ), chain AS (
        SELECT roots.blockchain_id, roots.chain_asset_id, posting.id, posting.direction, posting.amount
          FROM roots JOIN public.ledger_postings AS posting ON posting.id = roots.id
        UNION ALL
        SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
          FROM chain JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
    )
    SELECT chain.blockchain_id, chain.chain_asset_id,
           sum(CASE chain.direction WHEN 'credit' THEN chain.amount ELSE -chain.amount END)
      FROM chain
     GROUP BY 1, 2
$$;

COMMENT ON FUNCTION public.treasury_posted_sums(network uuid) IS
    'Rule: answers the treasury''s posted total per asset from the postings themselves: every root the treasury '
    'takes and its reversals, no gap credit. Mechanism: read only: the recount and the custody checks read it. It '
    'runs with JIT off (definitions/README.md, Planner settings). Without it: a recount would have nothing to '
    'rebuild the kept totals from.';

REVOKE ALL ON FUNCTION public.treasury_posted_sums(network uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.treasury_posted_sums(network uuid) TO fiatless_runtime;
