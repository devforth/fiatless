-- Rule: a reorg case opens open, with its payout's exact evidence, reverted transaction, signed intent and audit
--   event, one unresolved case per payout and one generation more than the last.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_case.
-- Without it: a reorg could be compensated twice, or on evidence that does not match the payout.
CREATE TRIGGER outbound_canonical_reorg_cases_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_case();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_insert_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: a reorg case opens open, with its payout''s exact evidence, reverted transaction, signed intent and '
    'audit event, one unresolved case per payout and one generation more than the last. Mechanism: row lock: BEFORE'
    ' INSERT row trigger running validate_new_outbound_canonical_reorg_case. Without it: a reorg could be '
    'compensated twice, or on evidence that does not match the payout.';
