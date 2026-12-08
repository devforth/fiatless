-- Rule: a reconciliation case opens pending and unclaimed, matching its signed intent.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_outbound_reconciliation_case.
-- Without it: a case could start claimed by a worker that never ran it, or for the wrong send.
CREATE TRIGGER outbound_reconciliation_cases_insert_guard BEFORE INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_reconciliation_case();
COMMENT ON TRIGGER outbound_reconciliation_cases_insert_guard ON public.outbound_reconciliation_cases IS
    'Rule: a reconciliation case opens pending and unclaimed, matching its signed intent. Mechanism: re-check only:'
    ' BEFORE INSERT row trigger running validate_new_outbound_reconciliation_case. Without it: a case could start '
    'claimed by a worker that never ran it, or for the wrong send.';
