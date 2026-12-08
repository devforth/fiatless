-- Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, spends
--   an attempt only on a fenced claim or an exact no-send deferral, and an operator resolves it only with an audit
--   event.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_reconciliation_case.
-- Without it: a stale worker could resolve a case another holds, or an operator close it unaudited.
CREATE TRIGGER outbound_reconciliation_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_reconciliation_case();
COMMENT ON TRIGGER outbound_reconciliation_cases_identity_guard ON public.outbound_reconciliation_cases IS
    'Rule: a reconciliation case is never deleted, keeps its identity and evidence, is claimed under a fence, '
    'spends an attempt only on a fenced claim or an exact no-send deferral, and an operator resolves it only with '
    'an audit event. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_outbound_reconciliation_case. Without it: a stale worker could resolve a case another holds, or an '
    'operator close it unaudited.';
