-- Rule: new postings settle the payout landings they post.
-- Mechanism: kept total: AFTER INSERT statement trigger running settle_landings_of_postings.
-- Without it: a settled payout would keep waiting in the landing queue.
CREATE TRIGGER ledger_postings_settle_landings AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_postings();
COMMENT ON TRIGGER ledger_postings_settle_landings ON public.ledger_postings IS
    'Rule: new postings settle the payout landings they post. Mechanism: kept total: AFTER INSERT statement trigger'
    ' running settle_landings_of_postings. Without it: a settled payout would keep waiting in the landing queue.';
