-- Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed payout's
--   settlement, an audited operator adjustment, or the exact inverse of an earlier posting.
-- Mechanism: re-check only: AFTER INSERT row trigger, deferred to commit, running
--   validate_ledger_posting_reference.
-- Without it: a balance could move with no chain effect, payout or audited decision behind it.
CREATE CONSTRAINT TRIGGER ledger_postings_reference_guard AFTER INSERT ON public.ledger_postings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_ledger_posting_reference();
COMMENT ON TRIGGER ledger_postings_reference_guard ON public.ledger_postings IS
    'Rule: every ledger posting matches the source it names: a canonical confirmed chain effect, a confirmed '
    'payout''s settlement, an audited operator adjustment, or the exact inverse of an earlier posting. Mechanism: '
    're-check only: AFTER INSERT row trigger, deferred to commit, running validate_ledger_posting_reference. '
    'Without it: a balance could move with no chain effect, payout or audited decision behind it.';
