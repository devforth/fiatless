-- Rule: new postings settle the payout landings they post.
-- Mechanism: kept total, per statement on ledger_postings. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: a settled payout would keep waiting in the landing queue.
CREATE OR REPLACE FUNCTION public.settle_landings_of_postings() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting
     WHERE waiting.withdrawal_id = ANY (ARRAY(
           SELECT posting.withdrawal_id FROM inserted AS posting
            WHERE posting.source_type = 'withdrawal_settlement' AND posting.withdrawal_id IS NOT NULL));
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.settle_landings_of_postings() IS
    'Rule: new postings settle the payout landings they post. Mechanism: kept total, per statement on '
    'ledger_postings. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without '
    'it: a settled payout would keep waiting in the landing queue.';

REVOKE ALL ON FUNCTION public.settle_landings_of_postings() FROM PUBLIC;

-- Rule: new postings settle the payout landings they post.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_postings.
-- Without it: a settled payout would keep waiting in the landing queue.
CREATE OR REPLACE TRIGGER ledger_postings_settle_landings AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_postings();
COMMENT ON TRIGGER ledger_postings_settle_landings ON public.ledger_postings IS
    'Rule: new postings settle the payout landings they post. Mechanism: kept total: AFTER INSERT statement trigger'
    ' running settle_landings_of_postings. Without it: a settled payout would keep waiting in the landing queue.';
