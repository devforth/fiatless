-- Rule: answers the posting a chain of reversals ends at.
-- Mechanism: read only: a helper the treasury totals call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a reversal of a reversal would be counted against the wrong root.
CREATE OR REPLACE FUNCTION public.posting_root(posting_id uuid) RETURNS uuid
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
    WITH RECURSIVE up AS (
        SELECT posting.id, posting.reverses_posting_id
          FROM public.ledger_postings AS posting WHERE posting.id = posting_id
        UNION ALL
        SELECT parent.id, parent.reverses_posting_id
          FROM up JOIN public.ledger_postings AS parent ON parent.id = up.reverses_posting_id
    )
    SELECT up.id FROM up WHERE up.reverses_posting_id IS NULL
$$;

COMMENT ON FUNCTION public.posting_root(posting_id uuid) IS
    'Rule: answers the posting a chain of reversals ends at. Mechanism: read only: a helper the treasury totals '
    'call. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a '
    'reversal of a reversal would be counted against the wrong root.';

REVOKE ALL ON FUNCTION public.posting_root(posting_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.posting_root(posting_id uuid) TO fiatless_runtime;
